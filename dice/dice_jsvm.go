package dice

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/console"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/dop251/goja_nodejs/require"
	esbuild "github.com/evanw/esbuild/pkg/api"
	fetch "github.com/fy0/gojax/fetch"
	"github.com/golang-module/carbon"
	"github.com/pkg/errors"
	"github.com/robfig/cron/v3"
	"github.com/samber/lo"
	"go.uber.org/zap"
	"gopkg.in/elazarl/goproxy.v1"

	"sealdice-core/static"
	"sealdice-core/utils/crypto"

	sealws "sealdice-core/utils/plugin/websocket"
)

var (
	// OfficialModPublicKey 官方 Mod 公钥
	OfficialModPublicKey = ``

	signRe = regexp.MustCompile(`^// sign\s+([^\r\n]+)?[\r\n]+$`)
)

var taskTimeRe = regexp.MustCompile(`^([0-1]?[0-9]|2[0-3]):([0-5][0-9])$`)

type PrinterFunc struct {
	d        *Dice
	isRecord bool
	recorder []string
}

func (p *PrinterFunc) doRecord(_ string, s string) {
	if p.isRecord {
		p.recorder = append(p.recorder, s)
	}
}

func (p *PrinterFunc) RecordStart() { p.recorder = []string{}; p.isRecord = true }
func (p *PrinterFunc) RecordEnd() []string {
	r := p.recorder
	p.recorder = []string{}
	return r
}

func (p *PrinterFunc) Log(s string) {
	p.doRecord("log", s)
	p.d.Logger.Info(s)
}

func (p *PrinterFunc) Warn(s string) { p.doRecord("warn", s); p.d.Logger.Warn(s) }

func (p *PrinterFunc) Error(s string) { p.doRecord("error", s); p.d.Logger.Error(s) }

// IsJsStartupSkipped 返回本次启动是否通过 --skip-js 跳过了 JS 自动加载且尚未手动重载。
func (d *Dice) IsJsStartupSkipped() bool {
	return d.jsStartupSkipped.Load()
}

// JsScriptListSnapshot 返回脚本列表与内置脚本摘要表的并发安全副本。
func (d *Dice) JsScriptListSnapshot() ([]JsScriptInfo, map[string]bool) {
	d.jsScriptListMu.RLock()
	defer d.jsScriptListMu.RUnlock()

	scripts := make([]JsScriptInfo, 0, len(d.JsScriptList))
	for _, info := range d.JsScriptList {
		if info == nil {
			continue
		}
		cp := *info
		cp.Grant = slices.Clone(info.Grant)
		cp.UpdateUrls = slices.Clone(info.UpdateUrls)
		cp.Depends = slices.Clone(info.Depends)
		scripts = append(scripts, cp)
	}
	digests := make(map[string]bool, len(d.JsBuiltinDigestSet))
	for k, v := range d.JsBuiltinDigestSet {
		digests[k] = v
	}
	return scripts, digests
}

// JsFindScriptByFilename 按文件名并发安全查找脚本元信息副本。
func (d *Dice) JsFindScriptByFilename(filename string) *JsScriptInfo {
	d.jsScriptListMu.RLock()
	defer d.jsScriptListMu.RUnlock()

	for _, info := range d.JsScriptList {
		if info != nil && info.Filename == filename {
			cp := *info
			cp.Grant = slices.Clone(info.Grant)
			cp.UpdateUrls = slices.Clone(info.UpdateUrls)
			cp.Depends = slices.Clone(info.Depends)
			return &cp
		}
	}
	return nil
}

func (d *Dice) disabledJsScriptsSnapshot() map[string]bool {
	d.jsScriptListMu.RLock()
	defer d.jsScriptListMu.RUnlock()
	return maps.Clone((&d.Config).DisabledJsScripts)
}

func formatJsScriptPath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return "./" + p
}

func (d *Dice) JsInit() {
	// 读取官方 Mod 公钥
	if pub, err := static.Scripts.ReadFile("scripts/seal_mod.public.pem"); err == nil && len(pub) > 0 {
		OfficialModPublicKey = string(pub)
	}
	// 允许在 JsEnable=false 的启动状态下通过 API 重启 JS：
	// 此时 ExtLoopManager 尚未初始化，需要在这里补齐。
	if d.ExtLoopManager == nil {
		d.ExtLoopManager = NewJsLoopManager()
	}
	// 清理目前的js相关
	d.jsClear()

	// 重建js vm
	reg := new(require.Registry)

	loop := eventloop.NewEventLoop(eventloop.EnableConsole(false),
		eventloop.WithRegistry(reg),
		eventloop.WithDebugLog(true),
		eventloop.WithLogger(d.Logger))
	_ = fetch.Enable(loop, goproxy.NewProxyHttpServer())
	printer := &PrinterFunc{d, false, []string{}}
	d.JsPrinter = printer
	reg.RegisterNativeModule("console", console.RequireWithPrinter(printer))

	versionID := d.ExtLoopManager.SetLoop(loop)

	d.JsScriptCron = cron.New()
	d.JsScriptCronLock = &sync.Mutex{}
	d.JsScriptCron.Start()
	// 单独给WebSocket一个Logger
	sealws.SetLogger(d.Logger)
	// 关闭之前的所有WebSocket
	sealws.GlobalConnManager.CloseAll()
	// 初始化
	loop.Run(func(vm *goja.Runtime) {
		vm.SetFieldNameMapper(goja.TagFieldNameMapper("jsbind", true))
		// 直接绑定进程内唯一全局随机源，避免再包一层无意义的适配。
		vm.SetRandSource(func() float64 {
			return float64(globalRandSource.Uint64()>>11) / (1 << 53)
		})

		// console 模块
		console.Enable(vm)

		sealws.Enable(vm, loop)
		// require 模块
		reg.Enable(vm)

		seal := vm.NewObject()

		vars := vm.NewObject()
		_ = seal.Set("vars", vars)
		_ = vars.Set("intGet", VarGetValueInt64)
		_ = vars.Set("intSet", VarSetValueInt64)
		_ = vars.Set("strGet", VarGetValueStr)
		_ = vars.Set("strSet", VarSetValueStr)
		_ = vars.Set("computedSet", VarSetValueComputed)
		_ = vars.Set("computedGet", VarGetValueComputed)

		ban := vm.NewObject()
		_ = seal.Set("ban", ban)
		_ = ban.Set("addBan", func(ctx *MsgContext, id string, place string, reason string) {
			(&d.Config).BanList.AddScoreBase(id, d.Config.BanList.ThresholdBan, place, reason, ctx)
			(&d.Config).BanList.SaveChanged(d)
		})
		_ = ban.Set("addTrust", func(ctx *MsgContext, id string, place string, reason string) {
			(&d.Config).BanList.SetTrustByID(id, place, reason)
			(&d.Config).BanList.SaveChanged(d)
		})
		_ = ban.Set("remove", func(ctx *MsgContext, id string) {
			_, ok := (&d.Config).BanList.GetByID(id)
			if !ok {
				return
			}
			if err := d.Config.BanList.DeleteByID(d, id); err != nil {
				panic(vm.NewGoError(err))
			}
		})
		_ = ban.Set("getList", func() []BanListInfoItem {
			var list []BanListInfoItem
			(&d.Config).BanList.Map.Range(func(key string, value *BanListInfoItem) bool {
				list = append(list, *value)
				return true
			})
			return list
		})
		_ = ban.Set("getUser", func(id string) *BanListInfoItem {
			i, ok := (&d.Config).BanList.GetByID(id)
			if !ok {
				return nil
			}
			cp := *i
			return &cp
		})

		ext := vm.NewObject()
		_ = seal.Set("ext", ext)
		_ = ext.Set("newCmdItemInfo", func() *CmdItemInfo {
			return &CmdItemInfo{IsJsSolveFunc: true, JSLoopVersion: versionID}
		})
		_ = ext.Set("newCmdExecuteResult", func(solved bool) CmdExecuteResult {
			return CmdExecuteResult{
				Matched: true,
				Solved:  solved,
			}
		})
		_ = ext.Set("new", func(name, author, version string) *ExtInfo {
			var official bool
			if d.JsLoadingScript != nil {
				official = d.JsLoadingScript.Official
			}
			return &ExtInfo{
				Name: name, Author: author, Version: version,
				GetDescText:   GetExtensionDesc,
				AutoActive:    true,
				IsJsExt:       true,
				Brief:         "一个JS自定义扩展",
				Official:      official,
				CmdMap:        CmdMapCls{},
				Source:        d.JsLoadingScript,
				JSLoopVersion: versionID,
			}
		})
		_ = ext.Set("find", func(name string) *ExtInfo {
			return d.ExtFind(name, true)
		})
		_ = ext.Set("register", func(realExt *ExtInfo) {
			defer func() {
				// 增加recover, 以免在scripts目录中存在名字冲突扩展时导致启动崩溃
				if e := recover(); e != nil {
					d.Logger.Error(e)
				}
			}()

			if strings.ToLower(realExt.Name) == "help" || strings.ToLower(realExt.Name) == "all" {
				panic("help 和 all 为保留关键字，无法作为插件名使用")
			}

			extName := realExt.Name

			// 1. 查找或创建 wrapper
			var wrapper *ExtInfo
			if existingWrapper, ok := d.ExtRegistry.Load(extName); ok && existingWrapper != nil && existingWrapper.IsWrapper {
				// 重载：复用已有 wrapper
				wrapper = existingWrapper
				wrapper.Author = realExt.Author
				wrapper.Version = realExt.Version
				wrapper.IsDeleted = false         // 重新激活（清除删除标记）
				wrapper.dice = d                  // 确保 dice 引用正确（可能从配置恢复时为 nil）
				wrapper.JSLoopVersion = versionID // 同步新的 loop 版本号，避免 callWithJsCheck 时版本不匹配
				d.ActiveWithGraphMu.Lock()
				wrapper.ActiveWith = append([]string(nil), realExt.ActiveWith...)
				d.ActiveWithGraph = nil
				d.ActiveWithGraphMu.Unlock()
			} else {
				// 首次加载：创建新 wrapper
				wrapper = &ExtInfo{
					Name:          extName,
					Author:        realExt.Author,
					Version:       realExt.Version,
					IsWrapper:     true,
					TargetName:    extName,
					IsDeleted:     false,
					GetDescText:   GetExtensionDesc,
					AutoActive:    realExt.AutoActive, // 复制真实扩展的 AutoActive 设置
					IsJsExt:       true,               // 标记为 JS 扩展
					Brief:         "一个JS自定义扩展",
					Official:      realExt.Official,
					ActiveWith:    append([]string(nil), realExt.ActiveWith...),
					CmdMap:        CmdMapCls{},
					JSLoopVersion: versionID,
					dice:          d,
				}
				// 注册 wrapper 到 ExtRegistry 和 ExtList
				d.RegisterExtension(wrapper)
			}

			// 2. 注册真实 ExtInfo 到 JsExtRegistry
			if d.JsExtRegistry == nil {
				d.JsExtRegistry = new(SyncMap[string, *ExtInfo])
			}
			d.JsExtRegistry.Store(extName, realExt)

			// 3. 设置真实 ExtInfo 的属性
			realExt.dice = d
			realExt.JSLoopVersion = versionID

			// 4. 更新全局扩展变更时间戳
			d.ExtUpdateTime = time.Now().Unix()

			// 5. 触发 OnLoad 回调
			if realExt.OnLoad != nil {
				realExt.OnLoad()
			}
		})
		_ = ext.Set("registerStringConfig", func(ei *ExtInfo, key string, defaultValue string, description string, group string) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			config := &ConfigItem{
				Key:          key,
				Type:         "string",
				Group:        group,
				Value:        defaultValue,
				DefaultValue: defaultValue,
				Description:  description,
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			return nil
		})
		_ = ext.Set("registerIntConfig", func(ei *ExtInfo, key string, defaultValue int64, description string, group string) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			config := &ConfigItem{
				Key:          key,
				Type:         "int",
				Group:        group,
				Value:        defaultValue,
				DefaultValue: defaultValue,
				Description:  description,
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			return nil
		})
		_ = ext.Set("registerBoolConfig", func(ei *ExtInfo, key string, defaultValue bool, description string, group string) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			config := &ConfigItem{
				Key:          key,
				Type:         "bool",
				Group:        group,
				Value:        defaultValue,
				DefaultValue: defaultValue,
				Description:  description,
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			return nil
		})
		_ = ext.Set("registerFloatConfig", func(ei *ExtInfo, key string, defaultValue float64, description string, group string) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			config := &ConfigItem{
				Key:          key,
				Type:         "float",
				Group:        group,
				Value:        defaultValue,
				DefaultValue: defaultValue,
				Description:  description,
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			return nil
		})
		_ = ext.Set("registerTemplateConfig", func(ei *ExtInfo, key string, defaultValue []string, description string, group string) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			config := &ConfigItem{
				Key:          key,
				Type:         "template",
				Group:        group,
				Value:        defaultValue,
				DefaultValue: defaultValue,
				Description:  description,
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			return nil
		})
		_ = ext.Set("registerOptionConfig", func(ei *ExtInfo, key string, defaultValue string, option []string, description string, group string) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			config := &ConfigItem{
				Key:          key,
				Type:         "option",
				Group:        group,
				Value:        defaultValue,
				DefaultValue: defaultValue,
				Option:       option,
				Description:  description,
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			return nil
		})
		_ = ext.Set("newConfigItem", func(ei *ExtInfo, key string, defaultValue interface{}, description string) *ConfigItem {
			if ei.dice == nil {
				panic(errors.New("请先完成此扩展的注册"))
			}
			return d.ConfigManager.NewConfigItem(key, defaultValue, description)
		})
		_ = ext.Set("registerConfig", func(ei *ExtInfo, config ...*ConfigItem) error {
			if ei.dice == nil {
				return errors.New("请先完成此扩展的注册")
			}
			d.ConfigManager.RegisterPluginConfig(ei.Name, config...)
			return nil
		})
		_ = ext.Set("getConfig", func(ei *ExtInfo, key string) *ConfigItem {
			if ei.dice == nil {
				return nil
			}
			return d.ConfigManager.getConfig(ei.Name, key)
		})
		_ = ext.Set("getStringConfig", func(ei *ExtInfo, key string) string {
			if ei.dice == nil || d.ConfigManager.getConfig(ei.Name, key).Type != "string" {
				panic("配置不存在或类型不匹配")
			}
			return d.ConfigManager.getConfig(ei.Name, key).Value.(string)
		})
		_ = ext.Set("getIntConfig", func(ei *ExtInfo, key string) int64 {
			if ei.dice == nil || d.ConfigManager.getConfig(ei.Name, key).Type != "int" {
				panic("配置不存在或类型不匹配")
			}
			return d.ConfigManager.getConfig(ei.Name, key).Value.(int64)
		})
		_ = ext.Set("getBoolConfig", func(ei *ExtInfo, key string) bool {
			if ei.dice == nil || d.ConfigManager.getConfig(ei.Name, key).Type != "bool" {
				panic("配置不存在或类型不匹配")
			}
			return d.ConfigManager.getConfig(ei.Name, key).Value.(bool)
		})
		_ = ext.Set("getFloatConfig", func(ei *ExtInfo, key string) float64 {
			if ei.dice == nil || d.ConfigManager.getConfig(ei.Name, key).Type != "float" {
				panic("配置不存在或类型不匹配")
			}
			return d.ConfigManager.getConfig(ei.Name, key).Value.(float64)
		})
		_ = ext.Set("getTemplateConfig", func(ei *ExtInfo, key string) []string {
			if ei.dice == nil || d.ConfigManager.getConfig(ei.Name, key).Type != "template" {
				panic("配置不存在或类型不匹配")
			}
			return d.ConfigManager.getConfig(ei.Name, key).Value.([]string)
		})
		_ = ext.Set("getOptionConfig", func(ei *ExtInfo, key string) string {
			if ei.dice == nil || d.ConfigManager.getConfig(ei.Name, key).Type != "option" {
				panic("配置不存在或类型不匹配")
			}
			return d.ConfigManager.getConfig(ei.Name, key).Value.(string)
		})
		_ = ext.Set("unregisterConfig", func(ei *ExtInfo, key ...string) {
			if ei.dice == nil {
				return
			}
			d.ConfigManager.UnregisterConfig(ei.Name, key...)
		})

		_ = ext.Set("registerTask", func(ei *ExtInfo, taskType string, value string, fn func(taskCtx JsScriptTaskCtx), key string, desc string, group string) *JsScriptTask {
			if ei.dice == nil {
				panic(errors.New("请先完成此扩展的注册"))
			}
			scriptCron := ei.dice.JsScriptCron
			if scriptCron == nil {
				panic(errors.New("插件cron未成功初始化")) // 按理是不会发生的
			}

			task := JsScriptTask{cron: scriptCron, key: key, task: fn, lock: ei.dice.JsScriptCronLock, logger: ei.dice.Logger}
			expr := value
			if key != "" {
				if config := d.ConfigManager.getConfig(ei.Name, key); config != nil {
					expr = config.Value.(string)
					// Stop old task
					if config.task != nil {
						config.task.Off()
					}
				}
			}

			switch taskType {
			case "cron":
				entryID, err := scriptCron.AddFunc(expr, func() {
					task.run()
				})
				if err != nil {
					panic("插件注册定时任务失败：" + err.Error())
				}
				task.taskType = taskType
				task.rawValue = expr
				task.cronExpr = expr
				task.entryID = &entryID
				ei.dice.Logger.Infof("插件注册定时任务：cron=%s", expr)
			case "daily":
				// 支持每天定时触发，24 小时表示
				cronExpr, err := parseTaskTime(expr)
				if err != nil {
					panic("插件注册定时任务失败：" + err.Error())
				}

				entryID, err := scriptCron.AddFunc(cronExpr, func() {
					task.run()
				})
				if err != nil {
					panic("插件注册定时任务失败：" + err.Error())
				}
				task.taskType = taskType
				task.rawValue = expr
				task.cronExpr = cronExpr
				task.entryID = &entryID
				ei.dice.Logger.Infof("插件注册定时任务：daily=%s", expr)
			default:
				panic(fmt.Sprintf("错误的任务类型：%s，当前仅支持 cron|daily", taskType))
			}

			if key != "" {
				config := d.ConfigManager.getConfig(ei.Name, key)

				switch taskType {
				case "cron":
					config = &ConfigItem{
						Key:          key,
						Type:         "task:cron",
						Group:        group,
						Value:        expr,
						DefaultValue: value,
						Description:  desc,
						task:         &task,
					}
				case "daily":
					config = &ConfigItem{
						Key:          key,
						Type:         "task:daily",
						Group:        group,
						Value:        expr,
						DefaultValue: value,
						Description:  desc,
						task:         &task,
					}
				}
				d.ConfigManager.RegisterPluginConfig(ei.Name, config)
			}

			if key == "" {
				// 如果不提供 key，手动避免 task 失去引用
				if ei.taskList == nil {
					ei.taskList = make([]*JsScriptTask, 0)
					ei.taskList = append(ei.taskList, &task)
				} else {
					ei.taskList = append(ei.taskList, &task)
				}
			}

			return &task
		})

		// COC规则自定义
		coc := vm.NewObject()
		_ = coc.Set("newRule", func() *CocRuleInfo {
			return &CocRuleInfo{}
		})
		_ = coc.Set("newRuleCheckResult", func() *CocRuleCheckRet {
			return &CocRuleCheckRet{}
		})
		_ = coc.Set("registerRule", func(rule *CocRuleInfo) bool {
			return d.CocExtraRulesAdd(rule)
		})
		_ = seal.Set("coc", coc)

		deck := vm.NewObject()
		_ = deck.Set("draw", func(ctx *MsgContext, deckName string, isShuffle bool) map[string]interface{} {
			exists, result, err := deckDraw(ctx, deckName, isShuffle)
			var errText string
			if err != nil {
				errText = err.Error()
			}
			return map[string]interface{}{
				"exists": exists,
				"err":    errText,
				"result": result,
			}
		})
		_ = deck.Set("reload", func() {
			DeckReload(d)
		})
		_ = seal.Set("deck", deck)

		_ = seal.Set("replyGroup", ReplyGroup)
		_ = seal.Set("replyPerson", ReplyPerson)
		_ = seal.Set("replyToSender", ReplyToSender)
		_ = seal.Set("memberBan", MemberBan)
		_ = seal.Set("memberKick", MemberKick)
		_ = seal.Set("format", DiceFormat)
		_ = seal.Set("formatTmpl", DiceFormatTmpl)
		_ = seal.Set("getCtxProxyFirst", GetCtxProxyFirst)

		// 1.2新增
		_ = seal.Set("newMessage", func() *Message {
			return &Message{}
		})
		_ = seal.Set("createTempCtx", CreateTempCtx)
		_ = seal.Set("applyPlayerGroupCardByTemplate", func(ctx *MsgContext, tmpl string) string {
			if tmpl != "" {
				ctx.Player.AutoSetNameTemplate = tmpl
			}
			if ctx.Player.AutoSetNameTemplate != "" {
				text, _ := SetPlayerGroupCardByTemplate(ctx, ctx.Player.AutoSetNameTemplate)
				return text
			}
			return ""
		})
		gameSystem := vm.NewObject()
		_ = gameSystem.Set("newTemplate", func(data string) error {
			tmpl, err := loadGameSystemTemplateFromData([]byte(data), "json")
			if err != nil {
				return errors.New("解析失败:" + err.Error())
			}
			ret := d.GameSystemTemplateAddEx(tmpl, true)
			if !ret {
				return errors.New("已存在同名模板")
			}
			return nil
		})
		_ = gameSystem.Set("newTemplateByYaml", func(data string) error {
			tmpl, err := loadGameSystemTemplateFromData([]byte(data), "yaml")
			if err != nil {
				return errors.New("解析失败:" + err.Error())
			}
			ret := d.GameSystemTemplateAddEx(tmpl, true)
			if !ret {
				return errors.New("已存在同名模板")
			}
			return nil
		})
		_ = seal.Set("gameSystem", gameSystem)
		_ = seal.Set("getCtxProxyAtPos", GetCtxProxyAtPos)
		_ = seal.Set("getVersion", func() map[string]interface{} {
			return map[string]interface{}{
				"versionCode":   VERSION_CODE,
				"version":       VERSION.String(),
				"versionSimple": VERSION_MAIN + VERSION_PRERELEASE,
				"versionDetail": map[string]interface{}{
					"major":         VERSION.Major(),
					"minor":         VERSION.Minor(),
					"patch":         VERSION.Patch(),
					"prerelease":    VERSION.Prerelease(),
					"buildMetaData": VERSION.Metadata(),
				},
			}
		})
		_ = seal.Set("getEndPoints", func() []*EndPointInfo {
			src := d.ImSession.EndPoints
			dst := make([]*EndPointInfo, len(src))
			copy(dst, src)
			return dst
		})

		_ = vm.Set("atob", func(s string) (string, error) {
			// Remove data URI scheme and any whitespace from the string.
			s = strings.ReplaceAll(s, "data:text/plain;base64,", "")
			s = strings.ReplaceAll(s, " ", "")

			// Decode the base64-encoded string.
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return "", errors.New("atob: 不合法的base64字串")
			}
			return string(b), nil
		})
		_ = vm.Set("btoa", func(s string) string {
			// 编码
			return base64.StdEncoding.EncodeToString([]byte(s))
		})
		// 1.2新增结束
		_ = seal.Set("setPlayerGroupCard", SetPlayerGroupCardByTemplate)
		_ = seal.Set("base64ToImage", Base64ToImageFunc())

		// Note: Szzrain 暴露dice对象给js会导致js可以调用dice的所有Export的方法
		// 这是不安全的, 所有需要用到dice实例的函数都可以以传入ctx作为替代
		// _ = seal.Set("inst", d)
		_ = vm.Set("__dirname", "")
		_ = vm.Set("seal", seal)

		// Note(Szzrain): 不要修改原型链, 会导致一些奇怪的问题，比如无法使用某些 TS 库
		//		_, _ = vm.RunString(`
		// let e = seal.ext.new('_', '', '');
		// e.__proto__.storageSet = function(k, v) {
		//  try {
		//    // 这里goja会强行抛出异常，等于是将返回error的函数转写成throw形式
		//    this.storageSetRaw(k, v)
		//  } catch (error) {
		//    throw error;
		//  }
		// }
		// e.__proto__.storageGet = function(k, v) {
		//  try {
		//    return this.storageGetRaw(k, v);
		//  } catch (error) {
		//    if (error.value.toString() !== 'not found') {
		//      throw error;
		//    }
		//  }
		// }
		// `)
		_, _ = vm.RunString(`Object.freeze(seal);Object.freeze(seal.deck);Object.freeze(seal.coc);Object.freeze(seal.ext);Object.freeze(seal.vars);`)
	})
	go func() {
		defer func() {
			if r := recover(); r != nil {
				d.Logger.Errorf("JS核心执行异常: %v 堆栈: %v", r, string(debug.Stack()))
			}
		}()
		loop.StartInForeground()
	}()
	// loop.Start()
	(&d.Config).JsEnable = true
	d.Logger.Info("已加载JS环境")
	d.MarkModified()
	d.Save(false)
}

func (d *Dice) JsShutdown() {
	d.JsReloadLock.Lock()
	defer d.JsReloadLock.Unlock()

	(&d.Config).JsEnable = false
	d.jsStartupSkipped.Store(false)
	d.jsClear()
	d.Logger.Info("已关闭JS环境")
	d.MarkModified()
	d.Save(false)
}

func (d *Dice) jsClear() {
	// Wrapper 架构：不再调用 ExtRemove，只清空 JsExtRegistry
	// 注意：不标记 wrapper 为 IsDeleted，否则重载期间消息到达会导致 wrapper 被移除
	// IsDeleted 只在 JsDelete/ExtRemove（永久删除脚本）时设置
	if d.JsScriptCron != nil {
		d.JsScriptCron.Stop()
		d.JsScriptCron = nil
	}

	// 清空/初始化 JsExtRegistry
	if d.JsExtRegistry != nil {
		d.JsExtRegistry.Range(func(_ string, ext *ExtInfo) bool {
			if ext != nil && ext.Storage != nil {
				_ = ext.StorageClose()
			}
			return true
		})
	}
	d.JsExtRegistry = new(SyncMap[string, *ExtInfo])

	// 清理coc扩展规则
	d.CocExtraRules = map[int]*CocRuleInfo{}
	// 清理脚本列表
	d.jsScriptListMu.Lock()
	d.JsScriptList = []*JsScriptInfo{}
	d.jsScriptListMu.Unlock()
	// 清理 JS 注册的规则模板，同时恢复内置、用户和已启用扩展包模板。
	if d.PackageManager == nil {
		d.resetGameSystemTemplates()
	} else if err := d.PackageManager.reloadTemplates(); err != nil {
		d.resetGameSystemTemplates()
		if d.Logger != nil {
			d.Logger.Errorf("JS 环境清理后恢复用户及 sealpack 规则模板失败，当前仅保留内置模板: %v", err)
		}
	}
	// JsEnable=false 的启动状态下 ExtLoopManager 可能尚未初始化
	if d.ExtLoopManager != nil {
		d.ExtLoopManager.SetLoop(nil)
	}
}

func isScriptFile(filename string) bool {
	temp := strings.ToLower(filepath.Ext(filename))
	return temp == ".js" || temp == ".ts"
}

// discoverJsScripts 扫描并解析内置、第三方及已启用扩展包中的 JS 脚本元数据，
// 完成依赖校验与拓扑排序，但不执行任何脚本代码。
func (d *Dice) discoverJsScripts() []*JsScriptInfo {
	builtinDigests := make(map[string]bool)
	discovered := make([]*JsScriptInfo, 0)

	path := filepath.Join(d.BaseConfig.DataDir, "scripts")
	builtinPath := filepath.Join(path, "_builtin")

	// 导出内置脚本数据
	builtinScripts, _ := fs.ReadDir(static.Scripts, "scripts")
	_ = os.MkdirAll(builtinPath, 0o755)
	for _, script := range builtinScripts {
		if !script.IsDir() && isScriptFile(script.Name()) {
			target := filepath.Join(builtinPath, script.Name())
			data, _ := static.Scripts.ReadFile("scripts/" + script.Name())
			builtinDigests[crypto.CalculateSHA512Str(data)] = true
			// 判断是否有更新后的内置脚本
			_, err := os.Stat(target)
			if errors.Is(err, os.ErrNotExist) {
				_ = os.WriteFile(target, data, 0o644)
			} else {
				// 检查同名内置脚本的签名，检查不通过则覆盖
				scriptData, _ := os.ReadFile(target)
				if ok, _ := CheckJsSign(scriptData); !ok {
					d.Logger.Warnf("已存在的内置脚本「%s」未通过校验，进行覆盖", script.Name())
					_ = os.WriteFile(target, scriptData, 0o644) //nolint:gosec
				}
			}
		}
	}

	var jsInfos []*JsScriptInfo
	// 解析内置脚本
	_ = filepath.Walk(builtinPath, func(p string, info fs.FileInfo, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				d.Logger.Errorf("遍历内置脚本路径失败(%s): %v", p, err)
			}
			return nil
		}
		if info == nil {
			return nil
		}
		if isScriptFile(p) {
			d.Logger.Info("正在读取内置脚本: ", p)
			data, readErr := os.ReadFile(p) //nolint:gosec
			if readErr != nil {
				d.Logger.Error("读取内置脚本失败(无法访问): ", readErr.Error())
				return nil
			}
			// 检查内置脚本签名，检查不通过则拒绝加载
			if ok, _ := CheckJsSign(data); ok {
				jsInfo, parseErr := d.jsParseMetaInto(&discovered, formatJsScriptPath(p), info.ModTime(), data, true)
				if parseErr != nil {
					d.Logger.Error("读取内置脚本失败(错误依赖)", parseErr.Error())
					return nil
				}
				jsInfos = append(jsInfos, jsInfo)
			} else {
				d.Logger.Warnf("内置脚本「%s」校验未通过，拒绝加载", p)
			}
		}
		return nil
	})

	// 解析第三方脚本
	_ = filepath.Walk(path, func(p string, info fs.FileInfo, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				d.Logger.Errorf("遍历脚本路径失败(%s): %v", p, err)
			}
			return nil
		}
		if info == nil {
			return nil
		}
		if info.IsDir() && info.Name() == "_builtin" {
			return fs.SkipDir
		}
		if isScriptFile(p) {
			d.Logger.Info("正在读取脚本: ", p)
			data, readErr := os.ReadFile(p) //nolint:gosec
			if readErr != nil {
				d.Logger.Error("读取脚本失败(无法访问): ", readErr.Error())
				return nil
			}
			jsInfo, parseErr := d.jsParseMetaInto(&discovered, formatJsScriptPath(p), info.ModTime(), data, false)
			if parseErr != nil {
				d.Logger.Error("读取脚本失败(错误依赖)", parseErr.Error())
				return nil
			}
			jsInfos = append(jsInfos, jsInfo)
		}
		return nil
	})

	// Load scripts from enabled packages.
	if d.PackageManager != nil {
		for _, scriptFile := range d.PackageManager.GetEnabledContentFiles("scripts") {
			if !isScriptFile(scriptFile.Path) {
				continue
			}
			info, err := os.Stat(scriptFile.Path)
			if err != nil {
				continue
			}
			d.Logger.Infof("loading package script: %s", scriptFile.Path)
			data, err := os.ReadFile(scriptFile.Path) //nolint:gosec
			if err != nil {
				d.Logger.Error("failed to read package script: ", err.Error())
				continue
			}
			jsInfo, err := d.jsParseMetaInto(&discovered, formatJsScriptPath(scriptFile.Path), info.ModTime(), data, false)
			if err != nil {
				d.Logger.Error("failed to parse package script: ", err.Error())
				continue
			}
			jsInfo.PackageID = scriptFile.PackageID
			jsInfos = append(jsInfos, jsInfo)
		}
	}

	// 检查依赖是否满足
	unloadKeySet := make(map[string]bool)
	var unloadInfos []string
	scripts, invalidInfoMap := checkJsScriptsDeps(jsInfos)
	if len(invalidInfoMap) > 0 {
		// 部分插件依赖不满足，不进行加载
		var infos []string
		for k, v := range invalidInfoMap {
			unloadKeySet[k] = true
			infos = append(infos, v...)
		}
		unloadInfos = append(unloadInfos, infos...)
	}
	// 分析加载顺序
	sortedJsInfos, invalidInfoMap := sortJsScripts(scripts)
	if len(invalidInfoMap) != 0 {
		// 部分插件存在循环依赖，不进行加载
		var infos []string
		for k, v := range invalidInfoMap {
			unloadKeySet[k] = true
			infos = append(infos, v...)
		}
		unloadInfos = append(unloadInfos, infos...)
	}
	if len(unloadInfos) > 0 {
		var keys []string
		for key := range unloadKeySet {
			keys = append(keys, key)
		}
		d.Logger.Warnf("插件「%s」拒绝加载：\n%s", strings.Join(keys, "、"), strings.Join(unloadInfos, "\n"))
	}

	d.jsScriptListMu.Lock()
	for _, info := range discovered {
		if info != nil && info.ErrText == "" {
			info.Enable = !(&d.Config).DisabledJsScripts[info.Name]
		}
	}
	d.JsBuiltinDigestSet = builtinDigests
	d.JsScriptList = discovered
	d.jsScriptListMu.Unlock()

	return sortedJsInfos
}

// JsDiscoverScriptsOnly 仅执行脚本发现与元数据解析，不运行任何 JS 代码（供 --skip-js 使用）。
func (d *Dice) JsDiscoverScriptsOnly() {
	_ = d.discoverJsScripts()
}

func (d *Dice) JsLoadScripts() {
	sortedJsInfos := d.discoverJsScripts()

	// 按顺序加载
	for _, jsInfo := range sortedJsInfos {
		if len(jsInfo.Depends) == 0 {
			d.Logger.Infof("正在加载脚本「%s:%s:%s」", jsInfo.Author, jsInfo.Name, jsInfo.Version)
		} else {
			var depends []string
			for _, dep := range jsInfo.Depends {
				depends = append(depends, dep.RawKey)
			}
			d.Logger.Infof("正在加载脚本「%s:%s:%s」，其依赖：%s", jsInfo.Author, jsInfo.Name, jsInfo.Version, strings.Join(depends, "、"))
		}

		d.JsLoadScriptRaw(jsInfo)
	}
	// 统一在所有脚本加载完后应用扩展默认设置
	// 新扩展激活采用延迟模式，在群组收到消息时通过 GetActivatedExtList 按需激活
	d.ApplyExtDefaultSettings()
}

func (d *Dice) JsReload() {
	d.JsReloadLock.Lock()
	defer d.JsReloadLock.Unlock()
	d.jsReloadLocked()
}

// TryJsReload 尝试非阻塞获取重载锁并执行 JS 重载；若已有重载正在进行则返回 false。
func (d *Dice) TryJsReload() bool {
	if !d.JsReloadLock.TryLock() {
		return false
	}
	defer d.JsReloadLock.Unlock()
	d.jsReloadLocked()
	return true
}

func (d *Dice) jsReloadLocked() {
	startTime := time.Now()
	d.Logger.Infof("JsReload: 开始重载")

	if d.JsScriptCron != nil {
		d.JsScriptCron.Stop()
		d.JsScriptCron = nil
	}

	// Wrapper 架构：设置重载标志，避免重载期间访问无效的 CmdMap
	d.JsReloading = true
	defer func() { d.JsReloading = false }()

	// Wrapper 架构：不再需要记录快照，wrapper 保留在群组中
	// jsClear 清空 JsExtRegistry，seal.ext.register 会复用 wrapper 并注册新的真实扩展

	d.JsInit()
	if d.ConfigManager != nil {
		_ = d.ConfigManager.Load()
	}
	d.JsLoadScripts()
	d.jsStartupSkipped.Store(false)

	// 更新扩展变更时间戳，触发延迟更新
	d.ExtUpdateTime = time.Now().Unix()

	d.MarkModified()
	d.Save(false)

	d.Logger.Infof("JsReload: 重载完成，耗时 %dms", time.Since(startTime).Milliseconds())
}

// JsExtSettingVacuum 清理已被删除的脚本对应的插件配置
//
// Deprecated: bug
func (d *Dice) JsExtSettingVacuum() {
	// NOTE(Xiangze Li): 这里jsInfo中的Name字段是JS文件头中定义的@name,
	// 而ExtDefaultSettings中的Name字段是插件的名称,
	// 这两者的内容没有任何关联, 也没有字段在两者之间建立关系, 因此不能用来匹配.
	//
	// 另外, 对于已经删除/禁用的JS, ExtDefaultSetting中的ExtItem指针可能是nil

	jsMap := map[string]bool{}
	scripts, _ := d.JsScriptListSnapshot()
	for _, jsInfo := range scripts {
		jsMap[jsInfo.Name] = true
	}

	idxToDel := []int{}
	for k, v := range d.Config.ExtDefaultSettings {
		if !v.ExtItem.IsJsExt {
			continue
		}
		if !jsMap[v.Name] {
			idxToDel = append(idxToDel, k)
		}
	}

	for i := len(idxToDel) - 1; i >= 0; i-- {
		idx := idxToDel[i]
		(&d.Config).ExtDefaultSettings = append((&d.Config).ExtDefaultSettings[:idx], (&d.Config).ExtDefaultSettings[idx+1:]...)
	}

	panic("DONT USE ME")
}

type Prop struct {
	Key   string `json:"key"`
	Value string `json:"value"`

	Name     string `json:"name"`
	Desc     string `json:"desc"`
	Required bool   `json:"required"`
	Default  string `json:"default"`
}

type SignStatus int8

const (
	// ErrorSign 错误签名
	ErrorSign SignStatus = -1
	// UnknownSign 无签名
	UnknownSign SignStatus = 0
	// OfficialSign 官方签名
	OfficialSign SignStatus = 1
)

type JsScriptInfo struct {
	/** 名称 */
	Name string `json:"name"`
	/** 是否启用 */
	Enable bool `json:"enable"`
	/** 版本 */
	Version string `json:"version"`
	/** 作者 */
	Author string `json:"author"`
	/** 许可协议 */
	License string `json:"license"`
	/** 网址 */
	HomePage string `json:"homepage"`
	/** 详细描述 */
	Desc string `json:"desc"`
	/** 所需权限 */
	Grant []string `json:"grant"`
	/** 更新时间 */
	UpdateTime int64 `json:"updateTime"`
	/** 安装时间 - 文件创建时间 */
	InstallTime int64 `json:"installTime"`
	/** 最近一条错误文本 */
	ErrText string `json:"errText"`
	/** 实际文件名 */
	Filename string `json:"filename"`
	/** 更新链接 */
	UpdateUrls []string `json:"updateUrls"`
	/** etag */
	Etag string `json:"etag"`
	/** 是否官方插件 */
	Official bool `json:"official"`
	/** 签名状态 */
	signStatus SignStatus
	/** 是否内置插件 */
	Builtin bool `json:"builtin"`
	/** 内容摘要 */
	Digest string `json:"-"`
	/** 依赖项 */
	Depends []JsScriptDepends `json:"depends"`
	/** 需要被编译 */
	needCompiled bool
	/** 扩展商店唯一 ID */
	StoreID string `json:"storeID"`
	/** Owning package ID */
	PackageID string `json:"packageID,omitempty"`
}

type JsScriptDepends struct {
	/** 作者 */
	Author string `json:"author"`
	/** 名称 */
	Name string `json:"name"`
	/** 版本限制 */
	Constraint *semver.Constraints `json:"constraint"`
	/** 原始依赖Key */
	RawKey string `json:"rawKey"`
}

func isJSAPIVersionCompatible(
	constraint *semver.Constraints,
	rawConstraint string,
	currentVersion *semver.Version,
	compatibleVersions []*semver.Version,
) bool {
	// 有特殊符号时，进行严格的版本检查（只检查当前版本）。
	if strings.ContainsAny(rawConstraint, "~*^<=>|") || strings.Contains(rawConstraint, " - ") {
		// SealPack 的最低/最高版本检查按 SemVer 优先级比较，预发行版本也参与排序。
		strictConstraint := *constraint
		strictConstraint.IncludePrerelease = true
		return strictConstraint.Check(currentVersion)
	}

	_, ok := lo.Find(compatibleVersions, func(version *semver.Version) bool {
		return constraint.Check(version)
	})
	return ok
}

func (d *Dice) JsParseMeta(s string, installTime time.Time, rawData []byte, builtin bool) (*JsScriptInfo, error) {
	var local []*JsScriptInfo
	info, err := d.jsParseMetaInto(&local, s, installTime, rawData, builtin)
	d.jsScriptListMu.Lock()
	d.JsScriptList = append(d.JsScriptList, local...)
	d.jsScriptListMu.Unlock()
	return info, err
}

func (d *Dice) jsParseMetaInto(target *[]*JsScriptInfo, s string, installTime time.Time, rawData []byte, builtin bool) (*JsScriptInfo, error) {
	// 读取文件内容填空，类似油猴脚本那种形式
	jsInfo := &JsScriptInfo{
		Name:        filepath.Base(s),
		Filename:    s,
		InstallTime: installTime.Unix(),
	}
	*target = append(*target, jsInfo)

	jsInfo.Builtin = builtin
	jsInfo.Digest = crypto.CalculateSHA512Str(rawData)

	// 解析签名
	official, signStatus := CheckJsSign(rawData)
	jsInfo.Official = official
	jsInfo.signStatus = signStatus

	// 解析信息
	fileText := string(rawData)
	re := regexp.MustCompile(`(?s)//[ \t]*==UserScript==[ \t]*\r?\n(.*)//[ \t]*==/UserScript==`)
	m := re.FindStringSubmatch(fileText)
	var errMsg []string

	if len(m) > 0 {
		text := m[0]
		re2 := regexp.MustCompile(`//[ \t]*@(\S+)\s+([^\r\n]+)`)
		data := re2.FindAllStringSubmatch(text, -1)
		updateUrls := make([]string, 0)

		for _, item := range data {
			v := strings.TrimSpace(item[2])
			switch item[1] {
			case "name":
				jsInfo.Name = v
			case "homepageURL":
				jsInfo.HomePage = v
			case "license":
				jsInfo.License = v
			case "author":
				jsInfo.Author = v
			case "version":
				jsInfo.Version = v
			case "description":
				v = strings.ReplaceAll(v, "\\n", "\n")
				jsInfo.Desc = v
			case "timestamp":
				timestamp, errParse := strconv.ParseInt(v, 10, 64)
				if errParse == nil {
					jsInfo.UpdateTime = timestamp
				} else {
					t := carbon.Parse(v)
					if t.IsValid() {
						jsInfo.UpdateTime = t.Timestamp()
					}
				}
			case "updateUrl":
				updateUrls = append(updateUrls, v)
			case "etag":
				jsInfo.Etag = v
			case "depends":
				dependsStr := strings.SplitN(v, ":", 2)
				if len(dependsStr) != 2 {
					errMsg = append(errMsg, fmt.Sprintf("插件「%s」指定依赖格式不正确，应为 作者:插件名:[SemVer版本约束，可选]，现为「%s」", jsInfo.Name, v))
					continue
				}
				author := dependsStr[0]
				name := dependsStr[1]
				var dependsInfo JsScriptDepends
				dependsInfo.Author = author
				dependsInfo.RawKey = v

				if strings.Contains(name, ":") {
					split := strings.SplitN(name, ":", 2)
					constraint, err := semver.NewConstraint(split[1])
					if err != nil {
						errMsg = append(errMsg, fmt.Sprintf("插件「%s」指定依赖格式不正确，应为 作者:插件名:[SemVer版本约束，可选]，现为「%s」", jsInfo.Name, v))
						continue
					}
					dependsInfo.Name = split[0]
					dependsInfo.Constraint = constraint
				} else {
					dependsInfo.Name = name
					dependsInfo.Constraint, _ = semver.NewConstraint("")
				}
				jsInfo.Depends = append(jsInfo.Depends, dependsInfo)
			case "sealVersion":
				vc, err := semver.NewConstraint(v)
				if err != nil {
					errMsg = append(errMsg, fmt.Sprintf("插件「%s」限制海豹版本的格式不正确，应满足semver版本范围语法，例如「1.4.0, >=1.4.0, 1.4.5-dev」等，当前为「%s」", jsInfo.Name, v))
					continue
				}

				if !isJSAPIVersionCompatible(vc, v, VERSION, VERSION_JSAPI_COMPATIBLE) {
					errMsg = append(errMsg, fmt.Sprintf("插件「%s」依赖的海豹版本限制在 %s，与海豹版本(%s)的JSAPI不兼容", jsInfo.Name, v, VERSION.String()))
				}
			case "needCompiled":
				jsInfo.needCompiled = true
			case "storeID":
				jsInfo.StoreID = v
			}
		}
		jsInfo.UpdateUrls = updateUrls
	}

	if strings.ToLower(filepath.Ext(jsInfo.Filename)) == ".ts" {
		jsInfo.needCompiled = true
	}
	if len(errMsg) > 0 {
		jsInfo.Enable = false
		jsInfo.ErrText = strings.Join(errMsg, "\n")
		return nil, errors.New(strings.Join(errMsg, "|"))
	}
	d.jsScriptListMu.RLock()
	disabled := (&d.Config).DisabledJsScripts[jsInfo.Name]
	d.jsScriptListMu.RUnlock()
	jsInfo.Enable = !disabled
	return jsInfo, nil
}

func (d *Dice) JsLoadScriptRaw(jsInfo *JsScriptInfo) {
	var err error
	d.jsScriptListMu.RLock()
	enabled := jsInfo.Enable
	d.jsScriptListMu.RUnlock()
	if enabled {
		d.JsLoadingScript = jsInfo
		var targetPath string
		if jsInfo.needCompiled {
			d.Logger.Infof("脚本<%s>正在经过编译处理……", jsInfo.Name)
			targetPath, err = tsScriptCompile(jsInfo.Filename)
			defer func(name string) {
				_ = os.Remove(name)
			}(targetPath)
		} else {
			targetPath = jsInfo.Filename
		}
		if err == nil {
			_, err = d.ExtLoopManager.GetWebLoop().RequireModule(targetPath)
		}
		d.JsLoadingScript = nil
	} else {
		d.Logger.Infof("脚本<%s>已被禁用，跳过加载", jsInfo.Name)
	}

	if err != nil {
		errText := err.Error()
		d.jsScriptListMu.Lock()
		jsInfo.ErrText = errText
		jsInfo.Enable = false
		d.jsScriptListMu.Unlock()
		d.Logger.Error("读取脚本失败(解析失败): ", errText)
	}
}

func tsScriptCompile(path string) (string, error) {
	script, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	compiled := esbuild.Transform(string(script), esbuild.TransformOptions{
		Loader: esbuild.LoaderTS,
	})
	if len(compiled.Errors) > 0 {
		var msg strings.Builder
		for _, e := range compiled.Errors {
			msg.WriteString(e.Text) // FIXME 优化错误信息展示
		}
		return "", errors.New(msg.String())
	}
	compiledPath, err := os.CreateTemp("", "compiled-*-"+filepath.Base(path))
	if err != nil {
		return "", err
	}
	defer func(compiledPath *os.File) {
		_ = compiledPath.Close()
	}(compiledPath)
	_, err = compiledPath.Write(compiled.Code)
	if err != nil {
		return "", err
	}
	return compiledPath.Name(), nil
}

func CheckJsSign(rawData []byte) (bool, SignStatus) {
	if OfficialModPublicKey == "" || len(rawData) == 0 {
		return false, UnknownSign
	}
	r := bufio.NewReader(bytes.NewReader(rawData))
	// 读取第一行判断签名
	fl, err := r.ReadBytes('\n')
	if err != nil {
		return false, UnknownSign
	}
	matches := signRe.FindSubmatch(fl)
	if len(matches) <= 1 {
		return false, UnknownSign
	}
	sign := string(matches[1])
	// 读取剩余内容
	data, err := io.ReadAll(r)
	if err != nil {
		return false, UnknownSign
	}
	err = crypto.RSAVerify(data, sign, OfficialModPublicKey)
	if err == nil {
		return true, OfficialSign
	}
	return false, ErrorSign
}

func JsDelete(d *Dice, jsInfo *JsScriptInfo) {
	dirpath := filepath.Dir(jsInfo.Filename)
	dirname := filepath.Base(dirpath)

	if strings.HasPrefix(dirname, "_") && strings.HasSuffix(dirname, ".deck") {
		// 可能是zip解压出来的，那么删除目录和压缩包
		_ = os.RemoveAll(dirpath)
		zipFilename := filepath.Join(filepath.Dir(dirpath), dirname[1:])
		_ = os.Remove(zipFilename)
	} else {
		_ = os.Remove(jsInfo.Filename)
	}

	// Wrapper 架构：标记 wrapper 为已删除并更新时间戳
	if d != nil {
		// 标记 wrapper 为已删除
		if d.ExtRegistry != nil {
			if wrapper, ok := d.ExtRegistry.Load(jsInfo.Name); ok && wrapper != nil && wrapper.IsWrapper {
				wrapper.IsDeleted = true
			}
		}

		// 从 JsExtRegistry 移除
		if d.JsExtRegistry != nil {
			if realExt, ok := d.JsExtRegistry.Load(jsInfo.Name); ok && realExt != nil && realExt.Storage != nil {
				_ = realExt.StorageClose()
			}
			d.JsExtRegistry.Delete(jsInfo.Name)
		}

		// 更新时间戳
		d.ExtUpdateTime = time.Now().Unix()
	}
}

func JsEnable(d *Dice, jsInfoName string) {
	d.jsScriptListMu.Lock()
	if (&d.Config).DisabledJsScripts == nil {
		(&d.Config).DisabledJsScripts = make(map[string]bool)
	}
	delete((&d.Config).DisabledJsScripts, jsInfoName)
	for _, jsInfo := range d.JsScriptList {
		if jsInfo != nil && jsInfo.Name == jsInfoName {
			jsInfo.Enable = true
		}
	}
	d.jsScriptListMu.Unlock()
	d.LastUpdatedTime = time.Now().Unix()
	d.Save(false)
}

func JsDisable(d *Dice, jsInfoName string) {
	d.jsScriptListMu.Lock()
	if (&d.Config).DisabledJsScripts == nil {
		(&d.Config).DisabledJsScripts = make(map[string]bool)
	}
	(&d.Config).DisabledJsScripts[jsInfoName] = true
	for _, jsInfo := range d.JsScriptList {
		if jsInfo != nil && jsInfo.Name == jsInfoName {
			jsInfo.Enable = false
		}
	}
	d.jsScriptListMu.Unlock()
	d.LastUpdatedTime = time.Now().Unix()
	d.Save(false)
}

func (d *Dice) JsCheckUpdate(jsScriptInfo *JsScriptInfo) (string, string, string, error) {
	// FIXME: dirty, copy from check deck update.
	if len(jsScriptInfo.UpdateUrls) == 0 {
		return "", "", "", errors.New("插件未提供更新链接")
	}

	statusCode, newData, err := GetCloudContent(jsScriptInfo.UpdateUrls, jsScriptInfo.Etag)
	if err != nil {
		return "", "", "", err
	}
	if statusCode == http.StatusNotModified {
		return "", "", "", errors.New("插件没有更新")
	}
	if statusCode != http.StatusOK {
		return "", "", "", errors.New("未获取到插件更新")
	}
	oldData, err := os.ReadFile(jsScriptInfo.Filename)
	if err != nil {
		return "", "", "", err
	}

	// 内容预处理
	if isPrefixWithUtf8Bom(oldData) {
		oldData = oldData[3:]
	}
	oldJs := strings.ReplaceAll(string(oldData), "\r\n", "\n")
	if isPrefixWithUtf8Bom(newData) {
		newData = newData[3:]
	}
	newJs := strings.ReplaceAll(string(newData), "\r\n", "\n")

	temp, err := os.CreateTemp("", "new-*-"+filepath.Base(jsScriptInfo.Filename))
	if err != nil {
		return "", "", "", err
	}
	defer func(temp *os.File) {
		_ = temp.Close()
	}(temp)

	_, err = temp.WriteString(newJs)
	if err != nil {
		return "", "", "", err
	}
	return oldJs, newJs, temp.Name(), nil
}

func (d *Dice) JsUpdate(jsScriptInfo *JsScriptInfo, tempFileName string) error {
	newData, err := os.ReadFile(tempFileName)
	_ = os.Remove(tempFileName)
	if err != nil {
		return err
	}
	if len(newData) == 0 {
		return errors.New("new data is empty")
	}
	// 更新插件，验证文件路径在脚本目录内以防止路径穿越
	scriptsDirAbs, err := filepath.Abs(filepath.Join(d.BaseConfig.DataDir, "scripts"))
	if err != nil {
		return fmt.Errorf("获取脚本目录绝对路径失败: %w", err)
	}
	filenameAbs, err := filepath.Abs(jsScriptInfo.Filename)
	if err != nil {
		return fmt.Errorf("获取脚本文件绝对路径失败: %w", err)
	}
	if !strings.HasPrefix(filenameAbs, scriptsDirAbs+string(filepath.Separator)) {
		return fmt.Errorf("script filename %q is outside scripts directory", jsScriptInfo.Filename)
	}
	err = os.WriteFile(filenameAbs, newData, 0o755) //nolint:gosec
	if err != nil {
		d.Logger.Errorf("插件“%s”更新时保存文件出错，%s", jsScriptInfo.Name, err.Error())
		return err
	}
	d.Logger.Infof("插件“%s”更新成功", jsScriptInfo.Name)
	return nil
}

func checkJsScriptsDeps(jsScripts []*JsScriptInfo) ([]*JsScriptInfo, map[string][]string) {
	canLoad := make([]*JsScriptInfo, 0, len(jsScripts))
	invalidInfoMap := make(map[string][]string)
	scriptMap := make(map[string]*JsScriptInfo)
	for _, jsScript := range jsScripts {
		key := fmt.Sprintf("%s:%s", jsScript.Author, jsScript.Name)
		scriptMap[key] = jsScript
	}

	// 检查依赖是否存在，且是否符合版本要求
	for _, script := range jsScripts {
		key := script.Author + ":" + script.Name
		if len(script.Depends) > 0 {
			for _, dep := range script.Depends {
				// 依赖是否存在
				depKey := fmt.Sprintf("%s:%s", dep.Author, dep.Name)
				depScript, ok := scriptMap[depKey]
				if !ok {
					invalidInfoMap[key] = append(invalidInfoMap[key],
						fmt.Sprintf("「%s」依赖的「%s」不存在，所需版本：%s", key, depKey, dep.Constraint.String()))
					continue
				}
				// 版本是否符合要求
				depVersion, vErr := semver.NewVersion(depScript.Version)
				if vErr != nil {
					invalidInfoMap[key] = append(invalidInfoMap[key],
						fmt.Sprintf(
							"「%s」依赖的「%s」无法正确识别版本，现为：%s",
							key, depKey, depScript.Version,
						))
					continue
				}
				if !dep.Constraint.Check(depVersion) {
					invalidInfoMap[key] = append(invalidInfoMap[key], fmt.Sprintf(
						"「%s」依赖的「%s」版本不满足要求：要求 %s，现为 %s",
						key, depKey, dep.Constraint.String(), depScript.Version,
					))
					continue
				}
			}
		}
		if len(invalidInfoMap[key]) == 0 {
			canLoad = append(canLoad, script)
		} else {
			script.Enable = false
			script.ErrText = strings.Join(invalidInfoMap[key], "\n")
		}
	}
	return canLoad, invalidInfoMap
}

// sortJsScripts 使用 Kahn 算法分析依赖加载顺序，同时保证所有内置脚本均在外置脚本前加载
func sortJsScripts(jsScripts []*JsScriptInfo) ([]*JsScriptInfo, map[string][]string) {
	type boxedScript struct {
		key string
		js  *JsScriptInfo
	}

	var queue []*boxedScript
	relations := make(map[string][]string)
	inDegrees := make(map[string]int)
	vertices := make(map[string]*boxedScript)
	// 为了方便计算，添加一个 builtin 节点作为所有外置插件的依赖，其依赖所有内置插件
	dummy := "sealdice:_builtin"
	vertices[dummy] = &boxedScript{
		key: dummy,
	}
	inDegrees[dummy] = 0
	for _, jsScript := range jsScripts {
		key := fmt.Sprintf("%s:%s", jsScript.Author, jsScript.Name)
		if len(jsScript.Depends) > 0 {
			for _, dep := range jsScript.Depends {
				depKey := fmt.Sprintf("%s:%s", dep.Author, dep.Name)
				relations[depKey] = append(relations[depKey], key)
				inDegrees[key]++
			}
		}
		if jsScript.Builtin {
			relations[key] = append(relations[key], dummy)
			inDegrees[dummy]++
		} else {
			relations[dummy] = append(relations[dummy], key)
			inDegrees[key]++
		}

		vertices[key] = &boxedScript{
			key: key,
			js:  jsScript,
		}
	}

	for key, vertex := range vertices {
		if inDegrees[key] == 0 {
			queue = append(queue, vertex)
		}
	}
	var boxedResult []*boxedScript
	for len(queue) > 0 {
		vertex := queue[0]
		queue = queue[1:]
		boxedResult = append(boxedResult, vertex)
		for _, key := range relations[vertex.key] {
			inDegrees[key]--
			if inDegrees[key] == 0 {
				queue = append(queue, vertices[key])
			}
		}
	}

	// 是否入度都归零了，未归零说明存在循环依赖
	infos := make(map[string][]string)
	for key, inDegree := range inDegrees {
		script := vertices[key].js
		if inDegree != 0 && script != nil {
			var deps []string
			for _, dep := range script.Depends {
				deps = append(deps, dep.RawKey)
			}
			infos[key] = append(infos[key], fmt.Sprintf("「%s」存在循环依赖，请检查，依赖列表：%s", key, strings.Join(deps, "、")))
			script.Enable = false
			script.ErrText = strings.Join(infos[key], "\n")
		}
	}

	var result []*JsScriptInfo
	for _, boxed := range boxedResult {
		if boxed.js != nil {
			result = append(result, boxed.js)
		}
	}
	return result, infos
}

type JsScriptTask struct {
	taskType string
	key      string
	rawValue string

	cron     *cron.Cron
	cronExpr string
	task     func(JsScriptTaskCtx)
	entryID  *cron.EntryID
	lock     *sync.Mutex

	logger *zap.SugaredLogger
}

type JsScriptTaskCtx struct {
	Now int64  `jsbind:"now"`
	Key string `jsbind:"key"`
}

func (t *JsScriptTask) run() {
	defer func() {
		if r := recover(); r != nil {
			t.logger.Errorf("插件定时任务异常: %v", r)
		}
	}()
	taskCtx := JsScriptTaskCtx{
		Now: time.Now().Unix(),
		Key: t.key,
	}
	defer t.lock.Unlock()
	t.lock.Lock()
	t.task(taskCtx)
}

func (t *JsScriptTask) On() bool {
	if t.entryID != nil {
		return true
	}
	entryID, err := t.cron.AddFunc(t.cronExpr, func() {
		t.run()
	})
	if err != nil {
		return false
	}
	t.entryID = &entryID
	return true
}

func (t *JsScriptTask) Off() bool {
	if t.entryID == nil {
		return true
	}
	t.cron.Remove(*t.entryID)
	t.entryID = nil
	return true
}

func (t *JsScriptTask) reset(expr string) error {
	if t.entryID != nil {
		t.Off()
		defer t.On()
	}

	t.rawValue = expr
	switch t.taskType {
	case "cron":
		t.cronExpr = expr
	case "daily":
		cronExpr, err := parseTaskTime(expr)
		if err != nil {
			return err
		}
		t.cronExpr = cronExpr
	default:
		return fmt.Errorf("unknown task type %s", t.taskType)
	}
	return nil
}

// parseTaskTime 将 24 小时时间转换为 cron 表达式
func parseTaskTime(taskTimeStr string) (string, error) {
	match := taskTimeRe.MatchString(taskTimeStr)
	if !match {
		return "", errors.New("仅接受 24 小时表示的时间作为每天的执行时间，如 0:05 13:30")
	}
	time, err := time.Parse("15:04", taskTimeStr)
	if err != nil {
		return "", err
	}
	cronExpr := fmt.Sprintf("%d %d * * *", time.Minute(), time.Hour())
	return cronExpr, nil
}

func (d *Dice) JsDownload(name string, url string, hash map[string]string) error {
	if len(url) == 0 {
		return errors.New("未提供下载链接")
	}
	statusCode, data, err := GetCloudContent([]string{url}, "")
	if err != nil {
		return err
	}
	if statusCode != http.StatusOK {
		return errors.New("无法获取插件内容")
	}

	// TODO 检查 hash

	// 内容预处理
	if isPrefixWithUtf8Bom(data) {
		data = data[3:]
	}
	deck := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))

	// TODO 检查签名

	target := filepath.Join(d.BaseConfig.DataDir, "scripts", name+".js")
	_, err = os.Stat(target)
	if !errors.Is(err, os.ErrNotExist) {
		d.Logger.Errorf("JS 插件“%s”下载时检查到同名文件", name)
		return errors.New("存在文件名相同的 JS 插件")
	}
	err = os.WriteFile(target, deck, 0755)
	if err != nil {
		d.Logger.Errorf("JS 插件“%s”下载时保存文件出错，%s", name, err.Error())
		return err
	}
	d.Logger.Infof("JS 插件“%s”下载成功", name)
	d.JsReload()
	d.MarkModified()
	return nil
}
