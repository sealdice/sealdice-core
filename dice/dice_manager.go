package dice

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja_nodejs/require"
	"github.com/robfig/cron/v3"
	"gopkg.in/yaml.v3"

	"sealdice-core/dice/service"
	"sealdice-core/logger"
	"sealdice-core/utils/dboperator/engine"
)

// MaxTrayTooltipPrefixLength 自定义托盘提示前缀的最大字符数。
const MaxTrayTooltipPrefixLength = 10

type VersionInfo struct {
	VersionLatest           string `json:"versionLatest"           yaml:"versionLatest"`
	VersionLatestDetail     string `json:"versionLatestDetail"     yaml:"versionLatestDetail"`
	VersionLatestCode       int64  `json:"versionLatestCode"       yaml:"versionLatestCode"`
	VersionLatestNote       string `json:"versionLatestNote"       yaml:"versionLatestNote"`
	MinUpdateSupportVersion int64  `json:"minUpdateSupportVersion" yaml:"minUpdateSupportVersion"`
	NewVersionURLPrefix     string `json:"newVersionUrlPrefix"     yaml:"newVersionUrlPrefix"`
	UpdaterURLPrefix        string `json:"updaterUrlPrefix"        yaml:"updaterUrlPrefix"`
}

type GroupNameCacheItem struct {
	Name string
	time int64
}

type DiceManager struct { //nolint:revive
	Dice                 *Dice
	Operator             engine.DatabaseOperator
	ServeAddress         string
	trayTooltip          string
	trayTooltipLock      sync.RWMutex
	Help                 *HelpManager
	IsHelpReloading      bool
	helpReloadLock       sync.Mutex
	UseDictForTokenizer  bool
	HelpDocEngineType    int
	progressExitGroupWin ProcessExitGroup

	IsNamesReloading bool
	NamesGenerator   *NamesGenerator
	NamesInfo        map[string]map[string][]string

	UIPasswordHash    string
	UIPasswordSalt    string
	uiPasswordLock    sync.RWMutex
	upgradeInProgress atomic.Bool
	AccessTokens      SyncMap[string, bool]
	IsReady           bool

	AutoBackupEnable    bool
	AutoBackupTime      string
	AutoBackupSelection BackupSelection
	backupEntryID       cron.EntryID

	// 备份自动清理配置
	BackupCleanStrategy  BackupCleanStrategy // 关闭 / 保留一定数量 / 保留一定时间
	BackupCleanKeepCount int                 // 保留的数量
	BackupCleanKeepDur   time.Duration       // 保留的时间
	BackupCleanTrigger   BackupCleanTrigger  // 触发方式: cron触发 / 随自动备份触发 (多种方式按位OR)
	BackupCleanCron      string              // 如果使用cron触发, 表达式
	backupCleanCronID    cron.EntryID

	// 数据库维护（增量页回收）定时任务
	dbMaintenanceEntryID cron.EntryID

	AppBootTime      int64
	AppVersionCode   int64
	AppVersionOnline *VersionInfo

	UpdateRequestChan      chan struct{}
	UpdateDownloadedChan   chan string
	RebootRequestChan      chan int
	UpdateCheckRequestChan chan int

	GroupNameCache SyncMap[string, *GroupNameCacheItem] // 群名缓存，全局共享, key string value *GroupNameCacheItem
	UserNameCache  SyncMap[string, *GroupNameCacheItem] // 用户缓存，全局共享, key string value *GroupNameCacheItem
	UserIDCache    SyncMap[string, int64]               // 用户id缓存 key username (string) value int64 目前仅Telegram adapter使用

	Cron                 *cron.Cron
	ServiceName          string
	JustForTest          bool
	JsRegistry           *require.Registry
	UpdateSealdiceByFile func(packName string) bool // 使用指定压缩包升级海豹，如果出错返回false，如果成功进程会自动结束

	ContainerMode bool          // 容器模式：禁用内置适配器，不允许使用内置Lagrange和旧的内置Gocq
	CleanupFlag   atomic.Uint32 // 1 为正在清理，0为普通状态
}

type Configs struct { //nolint:revive
	DiceConfigs       []BaseConfig `yaml:"diceConfigs"`
	ServeAddress      string       `yaml:"serveAddress"`
	TrayTooltip       string       `yaml:"trayTooltip"`
	WebUIAddress      string       `yaml:"webUIAddress"`
	HelpDocEngineType int          `yaml:"helpDocEngineType"`

	UIPasswordSalt string   `yaml:"UIPasswordFrontendSalt"`
	UIPasswordHash string   `yaml:"uiPasswordHash"`
	AccessTokens   []string `yaml:"accessTokens"` //nolint:gosec

	AutoBackupEnable    bool   `yaml:"autoBackupEnable"`
	AutoBackupTime      string `yaml:"autoBackupTime"`
	AutoBackupSelection uint64 `yaml:"autoBackupSelection"`

	BackupClean struct {
		Strategy  int    `yaml:"strategy"`
		KeepCount int    `yaml:"keepCount"`
		KeepDur   int64  `yaml:"keepDur"`
		Trigger   int    `yaml:"trigger"`
		Cron      string `yaml:"cron"`
	} `yaml:"backupClean"`

	ServiceName string `yaml:"serviceName"`

	ConfigVersion int `yaml:"configVersion"`
}

func (dm *DiceManager) GetDice() *Dice {
	return dm.Dice
}

func (dm *DiceManager) InitHelp() {
	_ = dm.reloadHelp(false)
}

func (dm *DiceManager) ReloadHelp() error {
	return dm.reloadHelp(true)
}

func (dm *DiceManager) reloadHelp(closeCurrent bool) error {
	log := logger.M()
	dm.helpReloadLock.Lock()
	defer dm.helpReloadLock.Unlock()

	dm.IsHelpReloading = true
	defer func() {
		dm.IsHelpReloading = false
	}()
	_ = os.MkdirAll("./data/helpdoc", 0755)
	if closeCurrent && dm.Help != nil {
		dm.Help.Close()
	}
	currentDice := dm.GetDice()
	if currentDice == nil {
		err := errors.New("Dice实例不存在")
		log.Error(err)
		return err
	}

	nextHelp := dm.Help
	if nextHelp == nil || closeCurrent {
		nextHelp = &HelpManager{EngineType: EngineType(dm.HelpDocEngineType)}
	}
	nextHelp.Load(currentDice, currentDice.CmdMap, currentDice.ExtList)
	if !nextHelp.IsAvailable() {
		err := errors.New("帮助文档搜索引擎不可用")
		log.Error(err)
		return err
	}
	dm.Help = nextHelp
	return nil
}

// LoadDice 初始化函数
func (dm *DiceManager) LoadDice() {
	log := logger.M()
	dm.AppVersionCode = VERSION_CODE
	dm.AppBootTime = time.Now().Unix()

	_ = os.MkdirAll(BackupDir, 0755)
	_ = os.MkdirAll("./data/images", 0755)
	_ = os.MkdirAll("./data/decks", 0755)
	_ = os.MkdirAll("./data/names", 0755)
	_ = os.WriteFile("./data/images/sealdice.png", IconPNG, 0644)

	// this can be shared by multiple runtimes
	dm.JsRegistry = new(require.Registry)

	dm.Cron = cron.New()
	dm.Cron.Start()

	dm.AccessTokens = SyncMap[string, bool]{}
	if dm.UIPasswordSalt == "" {
		// 旧版本升级，或新用户
		dm.UIPasswordSalt = RandStringBytesMaskImprSrcSB2(32)
	}
	dm.AutoBackupEnable = true
	dm.AutoBackupTime = "@every 12h" // 每12小时一次

	data, err := os.ReadFile("./data/dice.yaml")
	if err != nil {
		// 注意！！！！ 这里会退出，所以下面的都可能不执行！
		return
	}

	var dc Configs
	err = yaml.Unmarshal(data, &dc)
	if err != nil {
		log.Error("读取 data/dice.yaml 发生错误: 配置文件格式不正确", err)
		panic(err)
	}

	if dc.UIPasswordSalt == "" {
		// 旧版本升级
		dc.UIPasswordSalt = dm.UIPasswordSalt
	}

	dm.ServeAddress = dc.ServeAddress
	dm.SetTrayTooltip(dc.TrayTooltip)
	dm.HelpDocEngineType = dc.HelpDocEngineType
	dm.UIPasswordHash = dc.UIPasswordHash
	dm.UIPasswordSalt = dc.UIPasswordSalt

	dm.AutoBackupTime = dc.AutoBackupTime
	dm.AutoBackupEnable = dc.AutoBackupEnable
	dm.AutoBackupSelection = BackupSelection(dc.AutoBackupSelection)

	if dc.AutoBackupTime == "" {
		// 从旧版升级
		dm.AutoBackupEnable = true
		dm.AutoBackupTime = "@every 12h" // 每12小时一次
	}

	dm.BackupCleanStrategy = BackupCleanStrategy(dc.BackupClean.Strategy)
	dm.BackupCleanKeepCount = dc.BackupClean.KeepCount
	dm.BackupCleanKeepDur = time.Duration(dc.BackupClean.KeepDur)
	dm.BackupCleanTrigger = BackupCleanTrigger(dc.BackupClean.Trigger)
	dm.BackupCleanCron = dc.BackupClean.Cron

	for _, i := range dc.AccessTokens {
		dm.AccessTokens.Store(i, true)
	}

	if len(dc.DiceConfigs) > 0 {
		if len(dc.DiceConfigs) > 1 {
			log.Warnf("检测到 %d 个 diceConfigs 条目，运行时仅支持单实例，将只加载第一项 %q", len(dc.DiceConfigs), dc.DiceConfigs[0].Name)
		}
		newDice := new(Dice)
		newDice.BaseConfig = dc.DiceConfigs[0]
		newDice.ContainerMode = dm.ContainerMode
		dm.Dice = newDice
	}
}

func (dm *DiceManager) Save() {
	var dc Configs
	dc.ServeAddress = dm.ServeAddress
	dc.TrayTooltip = dm.GetTrayTooltip()
	dc.HelpDocEngineType = dm.HelpDocEngineType
	dc.UIPasswordSalt = dm.GetUIPasswordSalt()
	dc.UIPasswordHash = dm.GetUIPasswordHash()
	dc.AccessTokens = []string{}
	dc.AutoBackupTime = dm.AutoBackupTime
	dc.AutoBackupEnable = dm.AutoBackupEnable
	dc.AutoBackupSelection = uint64(dm.AutoBackupSelection)
	dc.BackupClean.Strategy = int(dm.BackupCleanStrategy)
	dc.BackupClean.KeepCount = dm.BackupCleanKeepCount
	dc.BackupClean.KeepDur = int64(dm.BackupCleanKeepDur)
	dc.BackupClean.Trigger = int(dm.BackupCleanTrigger)
	dc.BackupClean.Cron = dm.BackupCleanCron
	dc.ServiceName = dm.ServiceName
	dc.ConfigVersion = 9914

	dm.AccessTokens.Range(func(k string, v bool) bool {
		dc.AccessTokens = append(dc.AccessTokens, k)
		return true
	})

	if currentDice := dm.GetDice(); currentDice != nil {
		dc.DiceConfigs = append(dc.DiceConfigs, currentDice.BaseConfig)
	}

	data, err := yaml.Marshal(dc) //nolint:gosec
	if err == nil {
		_ = os.WriteFile("./data/dice.yaml", data, 0644)
	}
}

func (dm *DiceManager) GetTrayTooltip() string {
	dm.trayTooltipLock.RLock()
	defer dm.trayTooltipLock.RUnlock()
	return dm.trayTooltip
}

// NormalizeTrayTooltipPrefix 规范化托盘提示前缀，并按 Unicode 字符数限制长度。
func NormalizeTrayTooltipPrefix(tooltip string) string {
	tooltip = strings.TrimSpace(tooltip)
	runes := []rune(tooltip)
	if len(runes) > MaxTrayTooltipPrefixLength {
		return string(runes[:MaxTrayTooltipPrefixLength])
	}
	return tooltip
}

func (dm *DiceManager) SetTrayTooltip(tooltip string) {
	dm.trayTooltipLock.Lock()
	defer dm.trayTooltipLock.Unlock()
	dm.trayTooltip = NormalizeTrayTooltipPrefix(tooltip)
}

func (dm *DiceManager) InitDice(writer *logger.UIWriter) {
	log := logger.M()
	dm.UpdateRequestChan = make(chan struct{}, 1)
	dm.RebootRequestChan = make(chan int, 1)
	dm.UpdateCheckRequestChan = make(chan int, 1)
	dm.UpdateDownloadedChan = make(chan string, 1)

	dm.LoadNames()

	g, err := NewProcessExitGroup()
	if err != nil {
		log.Warn("进程组创建失败，若进程崩溃，gocqhttp进程可能需要手动结束。")
	} else {
		dm.progressExitGroupWin = g
	}

	if currentDice := dm.GetDice(); currentDice != nil {
		currentDice.Parent = dm
		currentDice.Init(dm.Operator, writer)
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Warn("帮助文档加载失败。可能是由于退出程序过快，帮助文档还未加载完成所致", r)
				if dm.Help != nil {
					log.Warn("帮助文件加载失败:", dm.Help.LoadingFn)
				}
			}
		}()
		// 加载帮助
		dm.InitHelp()
	}()

	dm.ResetAutoBackup()
	dm.ResetBackupClean()
	dm.ResetDBMaintenance()
}

func (dm *DiceManager) ResetAutoBackup() {
	log := logger.M()
	if dm.backupEntryID != 0 {
		dm.Cron.Remove(dm.backupEntryID)
		dm.backupEntryID = 0
	}
	if dm.AutoBackupEnable {
		var err error
		dm.backupEntryID, err = dm.Cron.AddFunc(dm.AutoBackupTime, func() {
			errBackup := dm.BackupAuto()
			if errBackup != nil {
				log.Errorf("自动备份失败: %v", errBackup)
				return
			}
			if errBackup = dm.BackupClean(true); errBackup != nil {
				log.Errorf("滚动清理备份失败: %v", errBackup)
			}
		})
		if err != nil {
			log.Errorf("设定的自动备份间隔有误: %v", err)
			return
		}
	}
}

func (dm *DiceManager) ResetBackupClean() {
	log := logger.M()
	if dm.backupCleanCronID > 0 {
		dm.Cron.Remove(dm.backupCleanCronID)
		dm.backupCleanCronID = 0
	}

	if (dm.BackupCleanTrigger & BackupCleanTriggerCron) > 0 {
		var err error
		dm.backupCleanCronID, err = dm.Cron.AddFunc(dm.BackupCleanCron, func() {
			errBackup := dm.BackupClean(false)
			if errBackup != nil {
				log.Errorf("定时清理备份失败: %v", errBackup)
			}
		})
		if err != nil {
			log.Errorf("设定的备份清理cron有误: %q %v", dm.BackupCleanCron, err)
			return
		}
	}
}

// ResetDBMaintenance 注册每天凌晨 3 点的数据库维护任务：
// 仅对 auto_vacuum=INCREMENTAL 的 SQLite 库执行增量页回收。
func (dm *DiceManager) ResetDBMaintenance() {
	log := logger.M()
	if dm.dbMaintenanceEntryID != 0 {
		dm.Cron.Remove(dm.dbMaintenanceEntryID)
		dm.dbMaintenanceEntryID = 0
	}
	if dm.Operator == nil {
		return
	}
	var err error
	dm.dbMaintenanceEntryID, err = dm.Cron.AddFunc("0 3 * * *", func() {
		service.DBIncrementalVacuum(dm.Operator)
	})
	if err != nil {
		log.Errorf("注册数据库维护定时任务失败: %v", err)
	}
}

func (dm *DiceManager) TryCreateDefault() {
	if dm.ServeAddress == "" {
		dm.ServeAddress = "0.0.0.0:3211"
	}

	if dm.GetDice() == nil {
		defaultDice := new(Dice)
		defaultDice.BaseConfig.Name = "default"
		defaultDice.Config.MessageDelayRangeStart = DefaultConfig.MessageDelayRangeStart
		defaultDice.Config.MessageDelayRangeEnd = DefaultConfig.MessageDelayRangeEnd
		defaultDice.MarkModified()
		defaultDice.ContainerMode = dm.ContainerMode
		dm.Dice = defaultDice
	}
}

func (dm *DiceManager) LoadNames() {
	dm.IsNamesReloading = true
	dm.NamesGenerator = &NamesGenerator{}
	dm.NamesGenerator.Load()
	dm.IsNamesReloading = false
}

func (dm *DiceManager) TryGetGroupName(id string) string {
	item, exists := dm.GroupNameCache.Load(id)
	if exists {
		return item.Name
	}
	return "%未知群名%"
}

// ShouldRefreshGroupInfo 检查是否应该刷新群信息，内置30秒CD
// 返回 true 表示可以刷新（不在CD中），false 表示在CD中应跳过
// 注意：返回 true 时会立即更新时间戳，防止并发调用重复触发刷新
func (dm *DiceManager) ShouldRefreshGroupInfo(id string) bool {
	now := time.Now().Unix()
	item, exists := dm.GroupNameCache.Load(id)
	if exists && now-item.time < 30 {
		return false // 30秒内不重复刷新
	}
	// 立即更新时间戳，防止并发重复刷新
	// 保留原有名称（如果存在），只更新时间
	name := ""
	if exists {
		name = item.Name
	}
	dm.GroupNameCache.Store(id, &GroupNameCacheItem{Name: name, time: now})
	return true
}

func (dm *DiceManager) TryGetUserName(id string) string {
	item, exists := dm.UserNameCache.Load(id)
	if exists {
		return item.Name
	}
	return "%未知用户%"
}

// GetUIPasswordHash 并发安全地读取 WebUI 访问密码哈希。
func (dm *DiceManager) GetUIPasswordHash() string {
	if dm == nil {
		return ""
	}
	dm.uiPasswordLock.RLock()
	defer dm.uiPasswordLock.RUnlock()
	return dm.UIPasswordHash
}

// GetUIPasswordSalt 并发安全地读取 WebUI 访问密码盐值。
func (dm *DiceManager) GetUIPasswordSalt() string {
	if dm == nil {
		return ""
	}
	dm.uiPasswordLock.RLock()
	defer dm.uiPasswordLock.RUnlock()
	return dm.UIPasswordSalt
}

// ClearAccessTokens 并发安全地清空所有访问令牌，避免直接覆写 sync.Map 引发数据竞争。
func (dm *DiceManager) ClearAccessTokens() {
	if dm == nil {
		return
	}
	dm.AccessTokens.Range(func(k string, _ bool) bool {
		dm.AccessTokens.Delete(k)
		return true
	})
}

// SetUIPasswordHash 并发安全地更新 WebUI 访问密码哈希并清空既有访问令牌。
// 写锁覆盖哈希更新与令牌清理全过程，与 VerifyAndStoreAccessToken 互斥，
// 防止旧密码登录在清空令牌后将迟到令牌写回。
func (dm *DiceManager) SetUIPasswordHash(hash string) {
	if dm == nil {
		return
	}
	dm.uiPasswordLock.Lock()
	defer dm.uiPasswordLock.Unlock()
	dm.UIPasswordHash = hash
	dm.ClearAccessTokens()
}

// VerifyAndStoreAccessToken 在同一把读锁内校验 WebUI 密码并写入新令牌，
// 确保改密清空令牌后不会再残留基于旧密码签发的有效会话。
func (dm *DiceManager) VerifyAndStoreAccessToken(password string, createToken func() (string, error)) (string, bool, error) {
	if dm == nil {
		return "", false, nil
	}
	dm.uiPasswordLock.RLock()
	defer dm.uiPasswordLock.RUnlock()
	if dm.UIPasswordHash != "" && dm.UIPasswordHash != password {
		return "", false, nil
	}
	token, err := createToken()
	if err != nil {
		return "", true, err
	}
	dm.AccessTokens.Store(token, true)
	return token, true, nil
}

// HasUIPassword 检查配置中是否已同时设置 WebUI 访问密码的 hash 与 salt。
func (dm *DiceManager) HasUIPassword() bool {
	if dm == nil {
		return false
	}
	dm.uiPasswordLock.RLock()
	defer dm.uiPasswordLock.RUnlock()
	return strings.TrimSpace(dm.UIPasswordHash) != "" &&
		strings.TrimSpace(dm.UIPasswordSalt) != ""
}

// TryBeginUpgrade 尝试占用进程级固件升级门闩，防止并发覆盖 ./new_package.*。
func (dm *DiceManager) TryBeginUpgrade() bool {
	return dm != nil && dm.upgradeInProgress.CompareAndSwap(false, true)
}

// EndUpgrade 释放固件升级门闩（仅在落盘或触发升级失败时调用）。
func (dm *DiceManager) EndUpgrade() {
	if dm != nil {
		dm.upgradeInProgress.Store(false)
	}
}
