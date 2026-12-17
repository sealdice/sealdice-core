package js_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"go.uber.org/zap"

	. "sealdice-core/api/v2/js"
	"sealdice-core/dice"
	cmn "sealdice-core/model/common/request"
)

func newStartupSkipAPIService(t *testing.T) (*dice.DiceManager, *dice.Dice, *Service) {
	t.Helper()
	t.Chdir(t.TempDir())
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir scripts: %v", err)
	}
	dm := &dice.DiceManager{SkipJSOnStartup: true}
	d := &dice.Dice{
		Parent:          dm,
		Logger:          zap.NewNop().Sugar(),
		SkipJSOnStartup: true,
		BaseConfig: dice.BaseConfig{
			DataDir: dataDir,
		},
		ImSession: &dice.IMSession{
			ServiceAtNew: new(dice.SyncMap[string, *dice.GroupInfo]),
			EndPoints:    []*dice.EndPointInfo{},
		},
		DirtyGroups:    new(dice.SyncMap[string, int64]),
		AttrsManager:   &dice.AttrsManager{},
		ExtLoopManager: dice.NewJsLoopManager(),
		ExtRegistry:    new(dice.SyncMap[string, *dice.ExtInfo]),
		JsExtRegistry:  new(dice.SyncMap[string, *dice.ExtInfo]),
		GameSystemMap:  new(dice.SyncMap[string, *dice.GameSystemTemplate]),
		ConfigManager:  dice.NewConfigManager(filepath.Join(dataDir, "configs", "plugin-configs.json")),
	}
	d.Config = dice.NewConfig(nil)
	d.Config.JsEnable = true
	d.Config.DisabledJsScripts = make(map[string]bool)
	dm.Dice = d

	t.Cleanup(func() {
		if d.JsScriptCron != nil {
			<-d.JsScriptCron.Stop().Done()
		}
		if d.ExtLoopManager != nil {
			d.ExtLoopManager.SetLoop(nil)
		}
	})
	return dm, d, NewService(dm)
}

func TestStartupSkipAPIFlowAllowsInspectDisableDeleteAndReload(t *testing.T) {
	_, d, svc := newStartupSkipAPIService(t)

	badFile := filepath.Join(d.BaseConfig.DataDir, "scripts", "bad.js")
	if err := os.WriteFile(badFile, []byte(`// ==UserScript==
// @name BadStartupPlugin
// @author Alice
// @version 1.0.0
// ==/UserScript==
while (true) {}
`), 0o644); err != nil {
		t.Fatalf("write bad.js: %v", err)
	}
	goodFile := filepath.Join(d.BaseConfig.DataDir, "scripts", "good.js")
	if err := os.WriteFile(goodFile, []byte(`// ==UserScript==
// @name GoodStartupPlugin
// @author Bob
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('good-api-startup', 'Bob', '1.0.0');
seal.ext.register(ext);
`), 0o644); err != nil {
		t.Fatalf("write good.js: %v", err)
	}
	registerTestPlugin(t, d, "existing-plugin")

	// 模拟 --skip-js 启动：仅发现脚本元数据并置位 startupSkipped，不执行任何脚本。
	d.ApplyJsStartupSkip()

	statusBefore, err := svc.GetStatus(t.Context(), &cmn.Empty{})
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if !statusBefore.Body.Item.Status || !statusBefore.Body.Item.StartupSkipped {
		t.Fatalf("expected status=true startupSkipped=true, got %+v", statusBefore.Body.Item)
	}

	// 启动跳过期间不应列出死配置，也不应允许删除死配置。
	deadBefore, err := svc.GetDeadConfigs(t.Context(), &cmn.Empty{})
	if err != nil {
		t.Fatalf("GetDeadConfigs failed: %v", err)
	}
	if len(deadBefore.Body.Item.Configs) != 0 {
		t.Fatalf("expected no dead configs during startup skip, got %+v", deadBefore.Body.Item.Configs)
	}
	if _, delDeadErr := svc.DeleteDeadConfigs(t.Context(), &DeleteDeadConfigsReq{
		Body: JsDeleteDeadConfigsReqBody{Names: []string{"existing-plugin"}},
	}); delDeadErr == nil {
		t.Fatal("expected DeleteDeadConfigs rejected during startup skip")
	}

	// 直接验证 GetList / Disable / Execute / Reload 流程。
	listResp, err := svc.GetList(t.Context(), &ListQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("GetList failed: %v", err)
	}
	if listResp.Body.Item.Total != 2 {
		t.Fatalf("expected 2 scripts listed after discovery, got %d", listResp.Body.Item.Total)
	}

	// 手动禁用坏脚本，保留好脚本。
	if _, err := svc.Disable(t.Context(), &NameReq{Body: JsNameReqBody{Name: "BadStartupPlugin"}}); err != nil {
		t.Fatalf("Disable failed: %v", err)
	}
	if !d.Config.DisabledJsScripts["BadStartupPlugin"] {
		t.Fatal("expected BadStartupPlugin recorded in DisabledJsScripts")
	}

	// 未初始化 EventLoop 时执行控制台代码应返回 400 BadRequest 且携带 --skip-js 提示，而非 panic。
	_, execErr := svc.Execute(t.Context(), &ExecuteReq{Body: JsExecuteReqBody{Value: "1+1"}})
	if execErr == nil {
		t.Fatal("expected Execute error before JS runtime is initialized")
	}
	var statusErr huma.StatusError
	if !errors.As(execErr, &statusErr) {
		t.Fatalf("expected huma.StatusError, got %T: %v", execErr, execErr)
	}
	if statusErr.GetStatus() != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 BadRequest, got %d (%v)", statusErr.GetStatus(), execErr)
	}
	if !strings.Contains(execErr.Error(), "--skip-js") {
		t.Fatalf("expected Execute error to mention --skip-js, got %q", execErr.Error())
	}

	// 手动重载后应加载 GoodStartupPlugin 且忽略已禁用的 BadStartupPlugin。
	reloadResp, err := svc.Reload(t.Context(), &cmn.Empty{})
	if err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if !reloadResp.Body.Item.Success {
		t.Fatal("expected Reload success")
	}
	if !d.JsExtRegistry.Exists("good-api-startup") {
		t.Fatal("expected good-api-startup loaded after manual reload")
	}

	statusResp, err := svc.GetStatus(t.Context(), &cmn.Empty{})
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if !statusResp.Body.Item.Status || statusResp.Body.Item.StartupSkipped {
		t.Fatalf("expected status=true startupSkipped=false after reload, got %+v", statusResp.Body.Item)
	}
}

func TestExecuteReturnsControlledErrorWhenPrinterNotReady(t *testing.T) {
	_, d, svc := newStartupSkipAPIService(t)
	d.JsInit()
	// 模拟事件循环已发布但 JsPrinter 尚未就绪或已置空的边界状态。
	d.JsPrinter = nil

	_, execErr := svc.Execute(t.Context(), &ExecuteReq{Body: JsExecuteReqBody{Value: "1+1"}})
	if execErr == nil {
		t.Fatal("expected controlled error when JsPrinter is nil")
	}
	var statusErr huma.StatusError
	if !errors.As(execErr, &statusErr) {
		t.Fatalf("expected huma.StatusError, got %T: %v", execErr, execErr)
	}
	if statusErr.GetStatus() != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 InternalServerError, got %d (%v)", statusErr.GetStatus(), execErr)
	}
}
