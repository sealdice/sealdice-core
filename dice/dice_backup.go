package dice

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alexmullins/zip"

	"sealdice-core/dice/service"
	"sealdice-core/logger"
	"sealdice-core/utils"
	"sealdice-core/utils/constant"
	"sealdice-core/utils/crypto"
)

const BackupDir = "./backups"

type BackupCleanStrategy int

const (
	BackupCleanStrategyDisabled BackupCleanStrategy = iota
	BackupCleanStrategyByCount
	BackupCleanStrategyByTime
)

type BackupCleanTrigger int

const (
	// BackupCleanTriggerCron 通过独立定时任务触发
	BackupCleanTriggerCron BackupCleanTrigger = 1 << iota
	// BackupCleanTriggerRotate 通过自动备份触发
	BackupCleanTriggerRotate
)

type backupConfigGlobal struct {
	Global  bool                         `json:"global"`
	Decks   bool                         `json:"decks"`
	HelpDoc bool                         `json:"helpDoc"`
	Censor  bool                         `json:"censor"`
	Names   bool                         `json:"names"`
	Images  bool                         `json:"images"`
	Dices   map[string]*backupConfigDice `json:"dices"`
}

type backupConfigDice struct {
	Accounts    bool `json:"accounts"`    // 帐号
	MiscConfig  bool `json:"miscConfig"`  // 综合设置
	PlayerData  bool `json:"playerData"`  // 用户数据
	CustomReply bool `json:"customReply"` // 文案模板
	CustomText  bool `json:"customText"`  // 自定义回复
	JSScripts   bool `json:"jsScripts"`   // JS脚本
}

type BackupSelection uint64

const (
	BackupSelectionJS BackupSelection = 1 << iota
	BackupSelectionDecks
	BackupSelectionHelpDoc
	BackupSelectionCensor
	BackupSelectionNames
	BackupSelectionImages

	BackupSelectionBasic     BackupSelection = 0
	BackupSelectionResources BackupSelection = BackupSelectionImages
	BackupSelectionAll       BackupSelection = BackupSelectionBasic |
		BackupSelectionJS |
		BackupSelectionDecks |
		BackupSelectionHelpDoc |
		BackupSelectionCensor |
		BackupSelectionNames |
		BackupSelectionResources
)

// statOptionalBackupDir 区分可选备份目录“不存在或非目录”（可跳过）与真实访问错误（需上报）。
func statOptionalBackupDir(statFn func(string) (fs.FileInfo, error), dir string) (bool, error) {
	info, err := statFn(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return info.IsDir(), nil
}

func (dm *DiceManager) Backup(sel BackupSelection, fromAuto bool) (string, error) {
	_ = os.MkdirAll(BackupDir, 0o755)
	currentDice := dm.GetDice()
	if currentDice == nil {
		return "", errors.New("Dice实例不存在")
	}
	logger := currentDice.Logger

	cfgGlb := backupConfigGlobal{
		Global: true,
		Dices:  map[string]*backupConfigDice{},
	}
	cfgDice := backupConfigDice{
		Accounts:    true,
		MiscConfig:  true,
		PlayerData:  true,
		CustomReply: true,
		CustomText:  true,
	}

	bakFn := "bak_" + time.Now().Format("060102_150405")
	if fromAuto {
		bakFn += "_auto"
	}
	bakFn += "_r" + strconv.FormatUint(uint64(sel), 16)
	fnHashed := crypto.CalculateSHA512Str([]byte(bakFn))[:8]
	bakFn += "_" + fnHashed + ".zip"

	fzip, openErr := os.OpenFile(filepath.Join(BackupDir, bakFn),
		os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if openErr != nil {
		return "", openErr
	}
	defer func() { _ = fzip.Close() }()

	writer := zip.NewWriter(fzip)
	defer func(writer *zip.Writer) {
		_ = writer.Close()
	}(writer)

	fileOK := func(fn string) bool {
		stat, err := os.Stat(fn)
		return err == nil && !stat.IsDir()
	}

	var firstBackupErr error
	recordBackupErr := func(err error) {
		if firstBackupErr == nil && err != nil {
			firstBackupErr = err
		}
	}

	checkOptionalDir := func(targetDice *Dice, label, dir string) bool {
		isDir, statErr := statOptionalBackupDir(os.Stat, dir)
		if statErr != nil {
			if targetDice != nil {
				targetDice.Logger.Errorf("备份 %s 失败: 无法访问目录 %s, 原因: %v", label, dir, statErr)
			} else {
				logger.Errorf("备份 %s 失败: 无法访问目录 %s, 原因: %v", label, dir, statErr)
			}
			recordBackupErr(statErr)
			return false
		}
		if !isDir {
			if targetDice != nil {
				targetDice.Logger.Warnf("备份 %s 失败: 不存在或不是目录", label)
			} else {
				logger.Warnf("备份 %s 失败: 不存在或不是目录", label)
			}
			return false
		}
		return true
	}

	backup := func(d *Dice, fn string) {
		file, err := os.Open(fn)
		if err != nil && !strings.Contains(fn, "session.token") {
			if d != nil {
				d.Logger.Errorf("备份文件失败: %s, 原因: %s", fn, err.Error())
			} else {
				logger.Errorf("备份文件失败: %s, 原因: %s", fn, err.Error())
			}
			recordBackupErr(err)
			return
		}
		defer file.Close()

		h := &zip.FileHeader{Name: fn, Method: zip.Deflate, Flags: 0x800}
		fileWriter, err := writer.CreateHeader(h)
		if err != nil {
			if d != nil {
				d.Logger.Errorf("备份文件失败: %s, 原因: %s", fn, err.Error())
			} else {
				logger.Errorf("备份文件失败: %s, 原因: %s", fn, err.Error())
			}
			recordBackupErr(err)
			return
		}

		_, err = io.Copy(fileWriter, file)
		if err != nil {
			if d != nil {
				d.Logger.Errorf("备份文件失败: %s, 原因: %s", fn, err.Error())
			} else {
				logger.Errorf("备份文件失败: %s, 原因: %s", fn, err.Error())
			}
			recordBackupErr(err)
		}
	}

	handleWalkErr := func(targetDice *Dice, path string, err error) bool {
		if err == nil {
			return false
		}
		// 根目录存在性已由 checkOptionalDir 前置确认；活动遍历中出现的任何错误（含中途文件消失）均视为备份失败。
		if targetDice != nil {
			targetDice.Logger.Errorf("备份目录遍历失败: %s, 原因: %v", path, err)
		} else {
			logger.Errorf("备份目录遍历失败: %s, 原因: %v", path, err)
		}
		recordBackupErr(err)
		return true
	}

	backupDir := func(path string, info fs.FileInfo, err error) error {
		if handleWalkErr(nil, path, err) || info == nil {
			return nil
		}
		if !info.IsDir() {
			backup(nil, path)
		}
		return nil
	}

	backup(nil, "data/dice.yaml")

	if sel&BackupSelectionDecks != 0 && checkOptionalDir(nil, "decks", "data/decks") {
		cfgGlb.Decks = true
		_ = filepath.Walk("data/decks", func(path string, info fs.FileInfo, err error) error {
			if handleWalkErr(nil, path, err) || info == nil {
				return nil
			}
			if !info.IsDir() {
				backup(nil, path)
				return nil
			}
			base := filepath.Base(path)
			// 跳过 deck 压缩包解压出的目录
			if strings.HasPrefix(base, "_") && strings.HasSuffix(base, ".deck") {
				if fileOK(filepath.Join(filepath.Dir(path), base[1:])) {
					return filepath.SkipDir
				}
			}
			return nil
		})
	}

	if sel&BackupSelectionHelpDoc != 0 && checkOptionalDir(nil, "helpdoc", "data/helpdoc") {
		cfgGlb.HelpDoc = true
		_ = filepath.Walk("data/helpdoc", backupDir)
	}

	if sel&BackupSelectionCensor != 0 && checkOptionalDir(nil, "censor", "data/censor") {
		cfgGlb.Censor = true
		_ = filepath.Walk("data/censor", backupDir)
	}

	if sel&BackupSelectionNames != 0 && checkOptionalDir(nil, "names", "data/names") {
		cfgGlb.Names = true
		_ = filepath.Walk("data/names", backupDir)
	}

	if sel&BackupSelectionImages != 0 && checkOptionalDir(nil, "images", "data/images") {
		cfgGlb.Images = true
		_ = filepath.Walk("data/images", backupDir)
	}

	withJS := sel&BackupSelectionJS != 0
	cfgDice.JSScripts = withJS

	d := currentDice
	cfgGlb.Dices[d.BaseConfig.Name] = &cfgDice
	dataDir := d.BaseConfig.DataDir

	backup(d, filepath.Join(dataDir, "serve.yaml"))
	if fn := filepath.Join(dataDir, "advanced.yaml"); fileOK(fn) {
		backup(d, fn)
	}
	if fn := filepath.Join(dataDir, "configs", "plugin-configs.json"); fileOK(fn) {
		backup(d, fn)
	}

	flushErr := service.FlushWAL(d.DBOperator.GetDataDB(constant.WRITE))
	if flushErr != nil {
		d.Logger.Errorf("备份时data数据库flush出错 错误为:%v", flushErr.Error())
	} else {
		backup(d, filepath.Join(dataDir, "data.db"))
	}
	flushErr = service.FlushWAL(d.DBOperator.GetLogDB(constant.WRITE))
	if flushErr != nil {
		d.Logger.Errorf("备份时logs数据库flush出错 错误为:%v", flushErr.Error())
	} else {
		backup(d, filepath.Join(dataDir, "data-logs.db"))
	}
	if d.CensorManager != nil && d.CensorManager.DB != nil {
		flushErr = service.FlushWAL(d.DBOperator.GetCensorDB(constant.WRITE))
		if flushErr != nil {
			d.Logger.Errorf("备份时censor数据库flush出错 %v", flushErr.Error())
		} else {
			backup(d, filepath.Join(dataDir, "data-censor.db"))
		}
	}

	backup(d, filepath.Join(dataDir, "configs/text-template.yaml"))

	replyDir := filepath.Join(dataDir, "extensions/reply")
	if checkOptionalDir(d, "reply", replyDir) {
		_ = filepath.WalkDir(replyDir, func(path string, info fs.DirEntry, err error) error {
			if handleWalkErr(d, path, err) || info == nil {
				return nil
			}
			// NOTE(Xiangze Li): copied from dice.ReplyReload. Should extract as function, but I'm lazy
			if info.IsDir() {
				if strings.EqualFold(info.Name(), "assets") || strings.EqualFold(info.Name(), "images") {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(info.Name(), ".reply") || info.Name() == "info.yaml" {
				return nil
			}

			ext := filepath.Ext(path)
			if ext == ".yaml" || ext == "" {
				backup(d, path)
			}
			return nil
		})
	}

	for _, i := range d.ImSession.EndPoints {
		if i.Platform == "QQ" {
			if pa, ok := i.Adapter.(*PlatformAdapterGocq); ok && pa.UseInPackClient {
				workDir := i.RelWorkDir
				if pa.BuiltinMode == "lagrange" {
					backup(d, filepath.Join(dataDir, workDir, "appsettings.json"))
					backup(d, filepath.Join(dataDir, workDir, "device.json"))
					backup(d, filepath.Join(dataDir, workDir, "keystore.json"))
				} else {
					backup(d, filepath.Join(dataDir, workDir, "config.yml"))
					backup(d, filepath.Join(dataDir, workDir, "device.json"))
					backup(d, filepath.Join(dataDir, workDir, "session.token"))
				}
			}
		}
	}

	if withJS {
		scriptsDir := filepath.Join(dataDir, "scripts")
		if checkOptionalDir(d, "scripts", scriptsDir) {
			_ = filepath.WalkDir(scriptsDir, func(path string, info fs.DirEntry, err error) error {
				if handleWalkErr(d, path, err) || info == nil {
					return nil
				}
				if info.IsDir() {
					if info.Name() == "_builtin" {
						return filepath.SkipDir
					}
					return nil
				}
				if filepath.Ext(info.Name()) == ".js" {
					backup(d, path)
				}
				return nil
			})
		}
		extDataDir := filepath.Join(dataDir, "extensions")
		if checkOptionalDir(d, "extensions", extDataDir) {
			_ = filepath.WalkDir(extDataDir, func(path string, info fs.DirEntry, err error) error {
				if handleWalkErr(d, path, err) || info == nil {
					return nil
				}
				if info.IsDir() {
					if filepath.Dir(path) == extDataDir {
						if ext := d.ExtFind(info.Name(), false); ext == nil || !ext.IsJsExt {
							return filepath.SkipDir
						}
					}
					return nil
				}
				backup(d, path)
				return nil
			})
		}
	}

	// 写入文件信息
	data, err := json.Marshal(map[string]interface{}{
		"config":      cfgGlb,
		"version":     VERSION.String(),
		"versionCode": VERSION_CODE,
	})
	if err != nil {
		recordBackupErr(err)
	} else {
		h := &zip.FileHeader{Name: "backup_info.json", Method: zip.Deflate, Flags: 0x800}
		fileWriter, createErr := writer.CreateHeader(h)
		if createErr != nil {
			recordBackupErr(createErr)
		} else if _, writeErr := fileWriter.Write(data); writeErr != nil {
			recordBackupErr(writeErr)
		}
	}

	if closeErr := writer.Close(); closeErr != nil {
		recordBackupErr(closeErr)
	}
	if firstBackupErr != nil {
		_ = fzip.Close()
		_ = os.Remove(fzip.Name())
		return "", firstBackupErr
	}

	return fzip.Name(), nil
}

func (dm *DiceManager) BackupAuto() error {
	_, err := dm.Backup(dm.AutoBackupSelection, true)
	return err
}

func (dm *DiceManager) BackupClean(fromAuto bool) (err error) {
	if dm.BackupCleanStrategy == BackupCleanStrategyDisabled {
		return nil
	}

	if fromAuto && (dm.BackupCleanTrigger&BackupCleanTriggerRotate == 0) {
		return nil
	}

	log := logger.M()
	log.Info("开始清理备份文件")

	backupDir, err := os.Open(BackupDir)
	if err != nil {
		return err
	}
	defer func() { _ = backupDir.Close() }()
	info, statErr := backupDir.Stat()
	if statErr != nil {
		return statErr
	}
	if !info.IsDir() {
		return fmt.Errorf("backup directory %q is not a directory", BackupDir)
	}

	files, err := backupDir.ReadDir(-1)
	if err != nil {
		return err
	}

	fileInfos := make([]os.FileInfo, 0, len(files))
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		if fi, err := f.Info(); err == nil {
			fileInfos = append(fileInfos, fi)
		}
	}

	sort.Sort(utils.ByModtime(fileInfos))

	var fileInfoOld []os.FileInfo

	logMsg := strings.Builder{}
	_, _ = fmt.Fprintf(&logMsg, "现有备份文件 %d 个, 清理模式为 ", len(fileInfos)) //nolint:gosec

	switch dm.BackupCleanStrategy {
	case BackupCleanStrategyByCount:
		_, _ = fmt.Fprintf(&logMsg, "保留一定数量(%d)", dm.BackupCleanKeepCount)
		if len(fileInfos) > dm.BackupCleanKeepCount {
			fileInfoOld = fileInfos[:len(fileInfos)-dm.BackupCleanKeepCount]
		}
	case BackupCleanStrategyByTime:
		threshold := time.Now().Add(-dm.BackupCleanKeepDur)
		_, _ = fmt.Fprintf(&logMsg, "保留一定时间(%v, %s)", dm.BackupCleanKeepDur, threshold.Format(time.DateTime))
		idx, _ := sort.Find(len(fileInfos), func(i int) int {
			return threshold.Compare(fileInfos[i].ModTime())
		})
		fileInfoOld = fileInfos[:idx]
	default:
		// no-op
	}

	_, _ = fmt.Fprintf(&logMsg, ", 有以下 %d 个将要被删除", len(fileInfoOld)) //nolint:gosec

	errDel := []string{}
	for i, fi := range fileInfoOld {
		_, _ = fmt.Fprintf(&logMsg, "\n%d. %s", i+1, fi.Name())     //nolint:gosec
		errDelete := os.Remove(filepath.Join(BackupDir, fi.Name())) //nolint:gosec
		if errDelete != nil {
			errDel = append(errDel, errDelete.Error())
		}
	}

	log.Info(logMsg.String())

	if len(errDel) > 0 {
		return errors.New("error(s) occured when deleting files:\n" + strings.Join(errDel, "\n"))
	}
	return nil
}
