package js

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/dop251/goja"
	"github.com/robfig/cron/v3"

	"sealdice-core/dice"
	cmn "sealdice-core/model/common/request"
	"sealdice-core/model/common/response"
	"sealdice-core/utils/paginate"
)

type Service struct {
	dice *dice.Dice
	dm   *dice.DiceManager
}

func NewService(dm *dice.DiceManager) *Service {
	return &Service{
		dice: dm.GetDice(),
		dm:   dm,
	}
}

// ============================================================
// Route registration
// ============================================================

func (s *Service) RegisterRoutes(grp *huma.Group) {
	huma.Get(grp, "/status", s.GetStatus, func(o *huma.Operation) {
		o.Description = "获取JS引擎状态"
	})
	huma.Get(grp, "/reload/status", s.GetReloadStatus, func(o *huma.Operation) {
		o.Description = "获取JS扩展重载状态与当前加载进度"
	})
	huma.Get(grp, "/list", s.GetList, func(o *huma.Operation) {
		o.Description = "获取JS插件分页列表"
	})
	huma.Get(grp, "/record", s.GetRecord, func(o *huma.Operation) {
		o.Description = "获取JS执行输出记录"
	})
	huma.Get(grp, "/configs", s.GetConfigs, func(o *huma.Operation) {
		o.Description = "获取插件配置"
	})
	huma.Get(grp, "/dead-configs", s.GetDeadConfigs, func(o *huma.Operation) {
		o.Description = "获取死配置列表"
	})
	huma.Post(grp, "/cron/check", s.CheckCron, func(o *huma.Operation) {
		o.Description = "检查Cron表达式"
	})
	huma.Get(grp, "/{name}/data/list", s.DataList, func(o *huma.Operation) {
		o.Description = "获取插件KV数据分页列表"
	})
	huma.Get(grp, "/{name}/data", s.DataGet, func(o *huma.Operation) {
		o.Description = "获取插件KV数据单个值"
	})
	huma.Get(grp, "/{name}/data/info", s.DataInfo, func(o *huma.Operation) {
		o.Description = "获取插件数据库统计信息"
	})
}

func (s *Service) RegisterProtectedRoutes(grp *huma.Group) {
	huma.Post(grp, "/reload", s.Reload, func(o *huma.Operation) {
		o.Description = "重载JS引擎"
	})
	huma.Post(grp, "/reload/interrupt", s.InterruptReload, func(o *huma.Operation) {
		o.Description = "手动中断当前JS扩展重载"
	})
	huma.Post(grp, "/reload/recover", s.RecoverReload, func(o *huma.Operation) {
		o.Description = "在JS扩展重载中断后执行恢复操作"
	})
	huma.Post(grp, "/shutdown", s.Shutdown, func(o *huma.Operation) {
		o.Description = "关闭JS引擎"
	})
	huma.Post(grp, "/enable", s.Enable, func(o *huma.Operation) {
		o.Description = "启用JS脚本"
	})
	huma.Post(grp, "/disable", s.Disable, func(o *huma.Operation) {
		o.Description = "禁用JS脚本"
	})
	huma.Post(grp, "/delete", s.Delete, func(o *huma.Operation) {
		o.Description = "删除JS脚本"
	})
	huma.Post(grp, "/execute", s.Execute, func(o *huma.Operation) {
		o.Description = "执行JS代码"
	})
	huma.Post(grp, "/check-update", s.CheckUpdate, func(o *huma.Operation) {
		o.Description = "检查JS脚本更新"
	})
	huma.Post(grp, "/update", s.Update, func(o *huma.Operation) {
		o.Description = "更新JS脚本"
	})
	huma.Post(grp, "/upload", s.Upload, func(o *huma.Operation) {
		o.Description = "上传JS脚本文件"
	})
	huma.Post(grp, "/configs", s.SetConfigs, func(o *huma.Operation) {
		o.Description = "保存插件配置"
	})
	huma.Post(grp, "/configs/reset", s.ResetConfig, func(o *huma.Operation) {
		o.Description = "重置插件配置项"
	})
	huma.Post(grp, "/dead-configs/delete", s.DeleteDeadConfigs, func(o *huma.Operation) {
		o.Description = "删除死配置"
	})
	huma.Post(grp, "/{name}/data", s.DataSet, func(o *huma.Operation) {
		o.Description = "设置插件KV数据"
	})
	huma.Post(grp, "/{name}/data/delete", s.DataDelete, func(o *huma.Operation) {
		o.Description = "删除插件KV数据"
	})
	huma.Post(grp, "/{name}/data/shrink", s.DataShrink, func(o *huma.Operation) {
		o.Description = "压缩插件数据库"
	})
}

// ============================================================
// Handlers – Public / Auth
// ============================================================

func (s *Service) GetStatus(_ context.Context, _ *cmn.Empty) (*StatusItemResponse, error) {
	return response.NewItemResponse(JsStatusResp{
		Status: s.dice.IsJsEnabled(),
	}), nil
}

func (s *Service) GetReloadStatus(_ context.Context, _ *cmn.Empty) (*ReloadStatusItemResponse, error) {
	return response.NewItemResponse(toJsReloadStatusResp(s.dice.GetJsReloadStatus())), nil
}

func (s *Service) GetList(_ context.Context, req *ListQuery) (*ListItemResponse, error) {
	reloadStatus := s.dice.GetJsReloadStatus()
	if !s.dice.IsJsEnabled() && reloadStatus.State != dice.JsReloadStateInterrupted {
		return response.NewItemResponse(JsListResp{Success: true, Data: []JsInfo{}, Total: 0}), nil
	}

	scripts, digests := s.dice.JsScriptListSnapshot()
	items := make([]JsInfo, 0, len(scripts))
	for i := range scripts {
		si := scripts[i]
		if req.Keyword != "" && !matchJSKeyword(&si, req.Keyword) {
			continue
		}
		items = append(items, JsInfo{
			JsScriptInfo:   si,
			HasConfig:      s.pluginHasConfig(si.Name),
			BuiltinUpdated: si.Builtin && !digests[si.Digest],
		})
	}

	sortJS(items, req.SortBy, req.SortOrder)

	page := paginate.Slice(items, req.Page, req.PageSize)
	return response.NewItemResponse(JsListResp{
		Success:  true,
		Data:     page.List,
		Total:    int(page.Total),
		Page:     page.Page,
		PageSize: page.PageSize,
	}), nil
}

func (s *Service) GetRecord(_ context.Context, _ *cmn.Empty) (*ExecuteItemResponse, error) {
	printer := s.dice.GetJsPrinter()
	if !s.dice.IsJsEnabled() || printer == nil {
		return response.NewItemResponse(JsExecuteResp{Outputs: []string{}}), nil
	}
	outputs := printer.RecordEnd()
	return response.NewItemResponse(JsExecuteResp{Outputs: outputs}), nil
}

func (s *Service) CheckCron(_ context.Context, req *CheckCronReq) (*CheckCronItemResponse, error) {
	expr := strings.TrimSpace(req.Body.Expr)
	if expr == "" {
		return nil, huma.Error400BadRequest("cron表达式不能为空")
	}
	if _, err := cron.ParseStandard(expr); err != nil {
		return nil, huma.Error400BadRequest("cron表达式格式错误")
	}
	return response.NewItemResponse(JsCheckCronResp{Valid: true}), nil
}

func (s *Service) GetConfigs(_ context.Context, req *struct {
	Name string `query:"name"`
}) (*ConfigMapItemResponse, error) {
	cm := s.dice.ConfigManager
	if cm == nil {
		return response.NewItemResponse(PluginConfigMap{}), nil
	}

	result := make(PluginConfigMap)
	for name, pc := range cm.Plugins {
		if req.Name != "" && name != req.Name {
			continue
		}
		configItems := make([]*dice.ConfigItem, 0, len(pc.OrderedConfigKeys))
		for _, key := range pc.OrderedConfigKeys {
			if ci, ok := pc.Configs[key]; ok {
				configItems = append(configItems, ci)
			}
		}
		result[name] = &APIPluginConfig{
			PluginName:        pc.PluginName,
			Configs:           configItems,
			OrderedConfigKeys: pc.OrderedConfigKeys,
		}
	}

	return response.NewItemResponse(result), nil
}

func (s *Service) GetDeadConfigs(_ context.Context, _ *cmn.Empty) (*DeadConfigsItemResponse, error) {
	cm := s.dice.ConfigManager
	if cm == nil {
		return response.NewItemResponse(DeadConfigsResp{Configs: []DeadConfig{}}), nil
	}

	// JS 关闭、重载中、存在禁用或加载失败脚本时，注册表不完整，不能安全判断死配置。
	if !s.canInspectDeadConfigs() {
		return response.NewItemResponse(DeadConfigsResp{Configs: []DeadConfig{}}), nil
	}

	var dead []DeadConfig
	for name := range cm.Plugins {
		if s.dice.JsExtRegistry.Exists(name) {
			continue
		}
		dead = append(dead, DeadConfig{Name: name})
	}
	sort.Slice(dead, func(i, j int) bool { return dead[i].Name < dead[j].Name })

	return response.NewItemResponse(DeadConfigsResp{Configs: dead}), nil
}

func (s *Service) DataList(_ context.Context, req *struct {
	Name string `path:"name"`
	DataListQuery
}) (*DataListItemResponse, error) {
	st, err := resolveStorage(s.dice, req.Name)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	resp, err := st.listKeys(req.Page, req.PageSize, req.Keyword)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(*resp), nil
}

func (s *Service) DataGet(_ context.Context, req *struct {
	Name string `path:"name"`
	Key  string `query:"key"`
}) (*DataValueItemResponse, error) {
	if req.Key == "" {
		return nil, huma.Error400BadRequest("key不能为空")
	}
	st, err := resolveStorage(s.dice, req.Name)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	kv, err := st.getValue(req.Key)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	return response.NewItemResponse(*kv), nil
}

func (s *Service) DataInfo(_ context.Context, req *NamePath) (*DataInfoItemResponse, error) {
	st, err := resolveStorage(s.dice, req.Name)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	info, err := st.info()
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(*info), nil
}

// ============================================================
// Handlers – Protected (write)
// ============================================================

func (s *Service) Reload(_ context.Context, _ *cmn.Empty) (*ReloadItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsReloadResp{Success: false, TestMode: true}), nil
	}
	res, err := s.dice.JsReloadWithOptions(dice.JsReloadOptions{
		Trigger:     "web",
		NonBlocking: true,
	})
	if err != nil {
		if errors.Is(err, dice.ErrJsReloadInProgress) {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(toJsReloadResp(res)), nil
}

func (s *Service) InterruptReload(_ context.Context, req *ReloadInterruptReq) (*ReloadInterruptItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsReloadInterruptResp{
			Accepted: false,
			TestMode: true,
			Message:  "展示模式不支持该操作",
			Status:   toJsReloadStatusResp(s.dice.GetJsReloadStatus()),
		}), nil
	}
	snap, alreadyRequested, err := s.dice.JsInterruptReload(dice.JsInterruptRequest{
		OpID:        strings.TrimSpace(req.Body.OpID),
		ExecID:      strings.TrimSpace(req.Body.ExecID),
		LoopVersion: req.Body.LoopVersion,
	})
	if err != nil {
		if errors.Is(err, dice.ErrJsReloadInvalidInterruptReq) {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if errors.Is(err, dice.ErrJsReloadNotActive) || errors.Is(err, dice.ErrJsReloadInterruptMismatch) {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(JsReloadInterruptResp{
		Accepted:         true,
		AlreadyRequested: alreadyRequested,
		Message:          snap.Message,
		Status:           toJsReloadStatusResp(snap),
	}), nil
}

func (s *Service) RecoverReload(_ context.Context, req *ReloadRecoverReq) (*ReloadItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsReloadResp{Success: false, TestMode: true}), nil
	}
	mode := dice.JsReloadRecoverMode(strings.TrimSpace(req.Body.Mode))
	res, _, err := s.dice.JsRecoverReload(mode, req.Body.SkipScripts)
	if err != nil {
		if errors.Is(err, dice.ErrJsReloadNotInterrupted) {
			return nil, huma.Error409Conflict(err.Error())
		}
		if errors.Is(err, dice.ErrJsReloadInProgress) ||
			errors.Is(err, dice.ErrJsReloadInvalidRecoverMode) ||
			errors.Is(err, dice.ErrJsReloadMissingSkipTarget) {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return nil, huma.Error500InternalServerError(err.Error())
	}
	resp := toJsReloadResp(res)
	if mode == dice.JsReloadRecoverModeKeepStopped {
		resp.Success = true
	}
	return response.NewItemResponse(resp), nil
}

func (s *Service) Shutdown(_ context.Context, _ *cmn.Empty) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if err := s.dice.JsShutdownWithCheck(); err != nil {
		if errors.Is(err, dice.ErrJsReloadInProgress) {
			return nil, huma.Error400BadRequest("正在重载中，请先中断或等待重载完成")
		}
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) Enable(_ context.Context, req *NameReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if req.Body.Name == "" {
		return nil, huma.Error400BadRequest("name不能为空")
	}
	dice.JsEnable(s.dice, req.Body.Name)
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) Disable(_ context.Context, req *NameReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if req.Body.Name == "" {
		return nil, huma.Error400BadRequest("name不能为空")
	}
	dice.JsDisable(s.dice, req.Body.Name)
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) Delete(_ context.Context, req *FilenameReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if s.dice.IsJsReloading() {
		return nil, huma.Error400BadRequest("正在重载中，请先等待完成或中断重载")
	}
	reloadStatus := s.dice.GetJsReloadStatus()
	if !s.dice.IsJsEnabled() && reloadStatus.State != dice.JsReloadStateInterrupted {
		return nil, huma.Error400BadRequest("js扩展支持已关闭")
	}
	if req.Body.Filename == "" {
		return nil, huma.Error400BadRequest("filename不能为空")
	}
	if si := s.dice.JsFindScriptByFilename(req.Body.Filename); si != nil {
		if err := dice.JsDeleteWithCheck(s.dice, si); err != nil {
			if errors.Is(err, dice.ErrJsReloadInProgress) {
				return nil, huma.Error400BadRequest("正在重载中，请先等待完成或中断重载")
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) Execute(_ context.Context, req *ExecuteReq) (*ExecuteItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsExecuteResp{Outputs: []string{}}), nil
	}
	if !s.dice.IsJsEnabled() {
		return nil, huma.Error400BadRequest("js扩展支持已关闭")
	}
	if s.dice.IsJsReloading() {
		return nil, huma.Error400BadRequest("JS 扩展正在重载中，请稍后再试")
	}
	if req.Body.Value == "" {
		return nil, huma.Error400BadRequest("value不能为空")
	}

	printer := s.dice.GetJsPrinter()
	if s.dice.ExtLoopManager == nil || printer == nil {
		return nil, huma.Error503ServiceUnavailable("JS 运行时已停止，请先重载 JS")
	}
	loop := s.dice.ExtLoopManager.GetWebLoop()
	if loop == nil {
		return nil, huma.Error503ServiceUnavailable("JS 运行时已停止，请先重载 JS")
	}

	printer.RecordStart()

	var lastRet goja.Value
	waitRun := make(chan struct{})
	scheduled := loop.RunOnLoop(func(vm *goja.Runtime) {
		defer close(waitRun)
		defer func() {
			if r := recover(); r != nil {
				printer.Error(fmt.Sprintf("JS脚本报错: %v", r))
			}
		}()

		code := fmt.Sprintf("(function(exports, require, module) { %s })();", req.Body.Value)
		ret, err := vm.RunString(code)
		_ = err
		lastRet = ret
	})
	if !scheduled {
		_ = printer.RecordEnd()
		return nil, huma.Error503ServiceUnavailable("JS 运行时已停止，请先重载 JS")
	}
	<-waitRun

	outputs := printer.RecordEnd()
	resp := JsExecuteResp{
		Ret:     lastRet,
		Outputs: outputs,
	}

	return response.NewItemResponse(resp), nil
}

func (s *Service) CheckUpdate(_ context.Context, req *CheckUpdateReq) (*CheckUpdateItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsCheckUpdateResp{Success: false, Err: "展示模式不支持该操作"}), nil
	}
	if req.Body.Filename == "" {
		return nil, huma.Error400BadRequest("filename不能为空")
	}
	if si := s.dice.JsFindScriptByFilename(req.Body.Filename); si != nil {
		old, newCode, tempFileName, errUpdate := s.dice.JsCheckUpdate(si)
		if errUpdate == nil {
			return response.NewItemResponse(JsCheckUpdateResp{
				Success:      true,
				Old:          old,
				New:          newCode,
				Format:       "javascript",
				Filename:     si.Filename,
				TempFileName: tempFileName,
			}), nil
		}
		return response.NewItemResponse(JsCheckUpdateResp{Success: false, Err: errUpdate.Error()}), nil
	}
	return response.NewItemResponse(JsCheckUpdateResp{Success: false, Err: "未找到脚本"}), nil
}

func (s *Service) Update(_ context.Context, req *UpdateReq) (*UpdateItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsUpdateResp{Success: false}), nil
	}
	if !s.dice.IsJsEnabled() {
		return nil, huma.Error400BadRequest("js扩展支持已关闭")
	}
	if req.Body.Filename == "" {
		return nil, huma.Error400BadRequest("filename不能为空")
	}
	if si := s.dice.JsFindScriptByFilename(req.Body.Filename); si != nil {
		if err := s.dice.JsUpdate(si, req.Body.TempFileName); err == nil {
			s.dice.MarkModified()
			return response.NewItemResponse(JsUpdateResp{Success: true}), nil
		}
		return response.NewItemResponse(JsUpdateResp{Success: false}), nil
	}
	return response.NewItemResponse(JsUpdateResp{Success: false}), nil
}

func (s *Service) Upload(_ context.Context, req *UploadReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}

	form := extractUploadForm(req.RawBody)
	if form == nil {
		return nil, huma.Error400BadRequest("未找到上传文件")
	}
	defer form.File.Close()

	sanitized := sanitizeFilename(form.File.Filename)
	if sanitized == "" {
		return nil, huma.Error400BadRequest("文件名非法")
	}

	dest := filepath.Join(s.dice.BaseConfig.DataDir, "scripts", sanitized)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, huma.Error500InternalServerError("创建目录失败")
	}
	out, err := os.Create(dest)
	if err != nil {
		return nil, huma.Error500InternalServerError("创建文件失败")
	}
	defer out.Close()
	if _, err := io.Copy(out, form.File); err != nil {
		return nil, huma.Error500InternalServerError("写入文件失败")
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) SetConfigs(_ context.Context, req *SetConfigsReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if !s.dice.IsJsEnabled() {
		return nil, huma.Error400BadRequest("js扩展支持已关闭")
	}
	if req.Body.Name == "" {
		return nil, huma.Error400BadRequest("name不能为空")
	}

	cm := s.dice.ConfigManager
	if cm == nil {
		return nil, huma.Error503ServiceUnavailable("配置管理器未就绪")
	}
	if err := cm.SetConfigs(req.Body.Name, req.Body.Config); err != nil {
		return nil, configWriteError(err)
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) ResetConfig(_ context.Context, req *ResetConfigReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if !s.dice.IsJsEnabled() {
		return nil, huma.Error400BadRequest("js扩展支持已关闭")
	}
	if req.Body.Name == "" {
		return nil, huma.Error400BadRequest("name不能为空")
	}
	cm := s.dice.ConfigManager
	if cm == nil {
		return nil, huma.Error503ServiceUnavailable("配置管理器未就绪")
	}
	if err := cm.ResetConfigs(req.Body.Name, req.Body.Keys); err != nil {
		return nil, configWriteError(err)
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func configWriteError(err error) error {
	if errors.Is(err, dice.ErrInvalidPluginConfig) {
		return huma.Error400BadRequest(err.Error())
	}
	return huma.Error500InternalServerError("保存配置失败", err)
}

func (s *Service) DeleteDeadConfigs(_ context.Context, req *DeleteDeadConfigsReq) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	cm := s.dice.ConfigManager
	// 与 GetDeadConfigs 一致：状态不完整时拒绝删除，防止误删仍在使用的插件配置。
	if !s.canInspectDeadConfigs() {
		return nil, huma.Error400BadRequest("JS 状态不完整，无法确认插件配置是否可删除，请先完成 JS 重载")
	}
	deadNames := make([]string, 0, len(req.Body.Names))
	for _, name := range req.Body.Names {
		if !s.dice.JsExtRegistry.Exists(name) {
			deadNames = append(deadNames, name)
		}
	}
	if err := cm.RemovePluginConfigs(deadNames); err != nil {
		return nil, huma.Error500InternalServerError("删除插件配置并写入文件失败: " + err.Error())
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) DataSet(_ context.Context, req *struct {
	Name string `path:"name"`
	DataSetReq
}) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if req.Body.Key == "" {
		return nil, huma.Error400BadRequest("key不能为空")
	}
	st, err := resolveStorage(s.dice, req.Name)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	if err := st.setValue(req.Body.Key, req.Body.Value); err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) DataDelete(_ context.Context, req *struct {
	Name string `path:"name"`
	DataDeleteReq
}) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	if len(req.Body.Keys) == 0 {
		return nil, huma.Error400BadRequest("keys不能为空")
	}
	st, err := resolveStorage(s.dice, req.Name)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	if err := st.deleteKeys(req.Body.Keys); err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

func (s *Service) DataShrink(_ context.Context, req *NamePath) (*SimpleItemResponse, error) {
	if s.dm.JustForTest {
		return response.NewItemResponse(JsSimpleResult{Success: false, TestMode: true}), nil
	}
	st, err := resolveStorage(s.dice, req.Name)
	if err != nil {
		return nil, huma.Error404NotFound(err.Error())
	}
	if err := st.shrink(); err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	return response.NewItemResponse(JsSimpleResult{Success: true}), nil
}

// ============================================================
// Helpers
// ============================================================

func (s *Service) pluginHasConfig(name string) bool {
	cm := s.dice.ConfigManager
	if cm == nil {
		return false
	}
	_, ok := cm.Plugins[name]
	return ok
}

func (s *Service) canInspectDeadConfigs() bool {
	if s.dice == nil || !s.dice.IsJsEnabled() || s.dice.JsReloading || s.dice.IsJsReloading() || s.dice.JsExtRegistry == nil {
		return false
	}
	reloadStatus := s.dice.GetJsReloadStatus()
	switch reloadStatus.State {
	case dice.JsReloadStatePreparing, dice.JsReloadStateLoading, dice.JsReloadStateInterrupting,
		dice.JsReloadStateInterrupted, dice.JsReloadStateFailed:
		return false
	case dice.JsReloadStateIdle, dice.JsReloadStateCompleted:
	default:
		return false
	}
	if len(reloadStatus.SkippedScripts) > 0 {
		return false
	}
	scripts, _ := s.dice.JsScriptListSnapshot()
	for i := range scripts {
		if !scripts[i].Enable {
			return false
		}
	}
	return true
}

func toJsReloadScriptDTO(s *dice.JsReloadScriptSnapshot) *JsReloadScriptDTO {
	if s == nil {
		return nil
	}
	return &JsReloadScriptDTO{
		ExecID:      s.ExecID,
		Name:        s.Name,
		Author:      s.Author,
		Filename:    s.Filename,
		DisplayFile: s.DisplayFile,
		StartedAt:   s.StartedAt,
		ElapsedMs:   s.ElapsedMs,
	}
}

func toJsSkippedDTOs(items []dice.JsSkippedScriptInfo) []JsSkippedScriptDTO {
	if len(items) == 0 {
		return []JsSkippedScriptDTO{}
	}
	out := make([]JsSkippedScriptDTO, 0, len(items))
	for _, item := range items {
		out = append(out, JsSkippedScriptDTO{
			Name:     item.Name,
			Author:   item.Author,
			Filename: item.Filename,
			Reason:   item.Reason,
		})
	}
	return out
}

func toJsReloadStatusResp(snap dice.JsReloadSnapshot) JsReloadStatusResp {
	return JsReloadStatusResp{
		State:                string(snap.State),
		OpID:                 snap.OpID,
		Trigger:              snap.Trigger,
		LoopVersion:          snap.LoopVersion,
		StartedAt:            snap.StartedAt,
		FinishedAt:           snap.FinishedAt,
		ElapsedMs:            snap.ElapsedMs,
		TotalScripts:         snap.TotalScripts,
		LoadedScripts:        snap.LoadedScripts,
		CurrentIndex:         snap.CurrentIndex,
		CurrentScript:        toJsReloadScriptDTO(snap.CurrentScript),
		InterruptedScript:    toJsReloadScriptDTO(snap.InterruptedScript),
		InterruptRequested:   snap.InterruptRequested,
		InterruptRequestedAt: snap.InterruptRequestedAt,
		RuntimeActive:        snap.RuntimeActive,
		KeepStopped:          snap.KeepStopped,
		SkippedScripts:       toJsSkippedDTOs(snap.SkippedScripts),
		Message:              snap.Message,
		Error:                snap.Error,
	}
}

func toJsReloadResp(res dice.JsReloadResult) JsReloadResp {
	return JsReloadResp{
		Success:           !res.Interrupted,
		State:             string(res.State),
		Interrupted:       res.Interrupted,
		OpID:              res.OpID,
		Message:           res.Message,
		InterruptedScript: toJsReloadScriptDTO(res.InterruptedScript),
		SkippedScripts:    toJsSkippedDTOs(res.SkippedScripts),
	}
}

func matchJSKeyword(si *dice.JsScriptInfo, kw string) bool {
	kw = strings.ToLower(kw)
	return strings.Contains(strings.ToLower(si.Name), kw) ||
		strings.Contains(strings.ToLower(si.Desc), kw) ||
		strings.Contains(strings.ToLower(si.Author), kw)
}

func sortJS(items []JsInfo, sortBy, sortOrder string) {
	desc := sortOrder == "desc"
	switch sortBy {
	case "author":
		sort.SliceStable(items, func(i, j int) bool {
			if desc {
				return items[i].Author > items[j].Author
			}
			return items[i].Author < items[j].Author
		})
	case "version":
		sort.SliceStable(items, func(i, j int) bool {
			if desc {
				return items[i].Version > items[j].Version
			}
			return items[i].Version < items[j].Version
		})
	case "installTime":
		sort.SliceStable(items, func(i, j int) bool {
			if desc {
				return items[i].InstallTime > items[j].InstallTime
			}
			return items[i].InstallTime < items[j].InstallTime
		})
	case "updateTime":
		sort.SliceStable(items, func(i, j int) bool {
			if desc {
				return items[i].UpdateTime > items[j].UpdateTime
			}
			return items[i].UpdateTime < items[j].UpdateTime
		})
	default:
		sort.SliceStable(items, func(i, j int) bool {
			if desc {
				return strings.ToLower(items[i].Name) > strings.ToLower(items[j].Name)
			}
			return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
		})
	}
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	return strings.TrimSpace(name)
}

func extractUploadForm(raw huma.MultipartFormFiles[UploadForm]) *UploadForm {
	data := raw.Data()
	if data != nil && data.File.IsSet {
		return data
	}
	if raw.Form == nil || len(raw.Form.File["file"]) == 0 {
		return nil
	}
	fh := raw.Form.File["file"][0]
	file, err := fh.Open()
	if err != nil {
		return nil
	}
	return &UploadForm{
		File: huma.FormFile{
			File:        file,
			ContentType: fh.Header.Get("Content-Type"),
			IsSet:       true,
			Size:        fh.Size,
			Filename:    fh.Filename,
		},
	}
}
