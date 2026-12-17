package js_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.uber.org/zap"

	. "sealdice-core/api/v2/js"
	"sealdice-core/dice"
	cmn "sealdice-core/model/common/request"
)

func newReloadAPIService(t *testing.T) (*dice.DiceManager, *dice.Dice, *Service) {
	t.Helper()
	t.Chdir(t.TempDir())
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir scripts: %v", err)
	}
	dm := &dice.DiceManager{}
	d := &dice.Dice{
		Parent: dm,
		Logger: zap.NewNop().Sugar(),
		BaseConfig: dice.BaseConfig{
			DataDir: dataDir,
		},
		ImSession: &dice.IMSession{
			ServiceAtNew: new(dice.SyncMap[string, *dice.GroupInfo]),
			EndPoints:    []*dice.EndPointInfo{},
		},
		DirtyGroups:   new(dice.SyncMap[string, int64]),
		AttrsManager:  &dice.AttrsManager{},
		ExtRegistry:   new(dice.SyncMap[string, *dice.ExtInfo]),
		JsExtRegistry: new(dice.SyncMap[string, *dice.ExtInfo]),
		GameSystemMap: new(dice.SyncMap[string, *dice.GameSystemTemplate]),
		ConfigManager: dice.NewConfigManager(filepath.Join(dataDir, "configs", "plugin-configs.json")),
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

func TestReloadStatusInterruptAndRecoverFlow(t *testing.T) {
	_, d, svc := newReloadAPIService(t)

	hangFile := filepath.Join(d.BaseConfig.DataDir, "scripts", "hang.js")
	if err := os.WriteFile(hangFile, []byte(`// ==UserScript==
// @name HangAPI
// @author Alice
// @version 1.0.0
// ==/UserScript==
while (true) {}
`), 0o644); err != nil {
		t.Fatalf("write hang.js: %v", err)
	}
	okFile := filepath.Join(d.BaseConfig.DataDir, "scripts", "ok.js")
	if err := os.WriteFile(okFile, []byte(`// ==UserScript==
// @name OkAPI
// @author Bob
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('ok-api-ext', 'Bob', '1.0.0');
seal.ext.register(ext);
`), 0o644); err != nil {
		t.Fatalf("write ok.js: %v", err)
	}
	registerTestPlugin(t, d, "some-plugin")

	type reloadRes struct {
		resp *ReloadItemResponse
		err  error
	}
	doneCh := make(chan reloadRes, 1)
	go func() {
		resp, err := svc.Reload(t.Context(), &cmn.Empty{})
		doneCh <- reloadRes{resp: resp, err: err}
	}()

	var status JsReloadStatusResp
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := svc.GetReloadStatus(t.Context(), &cmn.Empty{})
		if err != nil {
			t.Fatalf("GetReloadStatus error: %v", err)
		}
		status = resp.Body.Item
		if status.State == "loading" && status.CurrentScript != nil && status.CurrentScript.DisplayFile == "hang.js" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status.State != "loading" || status.CurrentScript == nil || status.CurrentScript.DisplayFile != "hang.js" {
		t.Fatalf("expected loading hang.js, got %+v", status)
	}

	// 错误的 execId 应返回 409 且不中断。
	if _, err := svc.InterruptReload(t.Context(), &ReloadInterruptReq{
		Body: JsReloadInterruptReqBody{
			OpID:        status.OpID,
			ExecID:      "wrong-exec",
			LoopVersion: status.LoopVersion,
		},
	}); err == nil {
		t.Fatal("expected error for mismatched execId")
	}

	// 发送正确绑定三元组的中断请求（不应被 JsReloadLock 阻塞）。
	intrResp, err := svc.InterruptReload(t.Context(), &ReloadInterruptReq{
		Body: JsReloadInterruptReqBody{
			OpID:        status.OpID,
			ExecID:      status.CurrentScript.ExecID,
			LoopVersion: status.LoopVersion,
		},
	})
	if err != nil {
		t.Fatalf("InterruptReload failed: %v", err)
	}
	if !intrResp.Body.Item.Accepted {
		t.Fatalf("expected interrupt accepted, got %+v", intrResp.Body.Item)
	}

	// 原始 /reload 请求应返回独立中断结果。
	select {
	case out := <-doneCh:
		if out.err != nil {
			t.Fatalf("Reload returned error: %v", out.err)
		}
		item := out.resp.Body.Item
		if item.Success || !item.Interrupted || item.State != "interrupted" {
			t.Fatalf("expected interrupted reload response, got %+v", item)
		}
		if item.InterruptedScript == nil || item.InterruptedScript.DisplayFile != "hang.js" {
			t.Fatalf("expected interrupted script hang.js, got %+v", item.InterruptedScript)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Reload response")
	}

	// 中断后列表仍可查看，但不可执行代码、不可删除死配置。
	listResp, err := svc.GetList(t.Context(), &ListQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("GetList failed: %v", err)
	}
	if listResp.Body.Item.Total != 2 {
		t.Fatalf("expected 2 scripts in list after interrupt, got %d", listResp.Body.Item.Total)
	}
	if _, execErr := svc.Execute(t.Context(), &ExecuteReq{Body: JsExecuteReqBody{Value: "1+1"}}); execErr == nil {
		t.Fatal("expected Execute rejected while JS runtime is stopped")
	}
	deadResp, err := svc.GetDeadConfigs(t.Context(), &cmn.Empty{})
	if err != nil {
		t.Fatalf("GetDeadConfigs error: %v", err)
	}
	if len(deadResp.Body.Item.Configs) != 0 {
		t.Fatalf("expected no dead configs when interrupted, got %+v", deadResp.Body.Item.Configs)
	}

	// 通过 /reload/recover 跳过 hang.js 恢复加载。
	recResp, err := svc.RecoverReload(t.Context(), &ReloadRecoverReq{
		Body: JsReloadRecoverReqBody{Mode: "skip_script"},
	})
	if err != nil {
		t.Fatalf("RecoverReload(skip_script) failed: %v", err)
	}
	recItem := recResp.Body.Item
	if !recItem.Success || recItem.Interrupted || recItem.State != "completed" {
		t.Fatalf("expected completed recovery, got %+v", recItem)
	}
	if len(recItem.SkippedScripts) != 1 || recItem.SkippedScripts[0].Name != "HangAPI" {
		t.Fatalf("expected HangAPI skipped, got %+v", recItem.SkippedScripts)
	}
	// 存在临时跳过脚本时，仍不能将未加载插件误判为死配置。
	deadAfterSkip, err := svc.GetDeadConfigs(t.Context(), &cmn.Empty{})
	if err != nil {
		t.Fatalf("GetDeadConfigs after skip error: %v", err)
	}
	if len(deadAfterSkip.Body.Item.Configs) != 0 {
		t.Fatalf("expected no dead configs when scripts are temporarily skipped, got %+v", deadAfterSkip.Body.Item.Configs)
	}
}

func TestReloadEndpointsRespectDemoMode(t *testing.T) {
	dm, _, svc := newReloadAPIService(t)
	dm.JustForTest = true

	if _, err := svc.GetReloadStatus(t.Context(), &cmn.Empty{}); err != nil {
		t.Fatalf("GetReloadStatus should work in demo mode: %v", err)
	}

	intrResp, err := svc.InterruptReload(t.Context(), &ReloadInterruptReq{
		Body: JsReloadInterruptReqBody{OpID: "op-1"},
	})
	if err != nil {
		t.Fatalf("InterruptReload in demo mode error: %v", err)
	}
	if !intrResp.Body.Item.TestMode || intrResp.Body.Item.Accepted {
		t.Fatalf("expected TestMode=true Accepted=false, got %+v", intrResp.Body.Item)
	}

	recResp, err := svc.RecoverReload(t.Context(), &ReloadRecoverReq{
		Body: JsReloadRecoverReqBody{Mode: "reload_all"},
	})
	if err != nil {
		t.Fatalf("RecoverReload in demo mode error: %v", err)
	}
	if !recResp.Body.Item.TestMode || recResp.Body.Item.Success {
		t.Fatalf("expected TestMode=true Success=false, got %+v", recResp.Body.Item)
	}
}

func TestReloadAPIGuardsKeepStoppedConflictAndNilPrinterExecute(t *testing.T) {
	_, d, svc := newReloadAPIService(t)

	// 未处于 Interrupted 状态时调用 keep_stopped 必须返回 409 Conflict。
	_, err := svc.RecoverReload(t.Context(), &ReloadRecoverReq{
		Body: JsReloadRecoverReqBody{Mode: "keep_stopped"},
	})
	var statusErr huma.StatusError
	if !errors.As(err, &statusErr) || statusErr.GetStatus() != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for keep_stopped when idle, got err=%v", err)
	}

	// JsPrinter 为 nil 时调用 Execute 必须返回 503 而不是 nil panic。
	d.JsInit()
	d.JsPrinter = nil
	_, execErr := svc.Execute(t.Context(), &ExecuteReq{
		Body: JsExecuteReqBody{Value: "1+1"},
	})
	var execStatus huma.StatusError
	if !errors.As(execErr, &execStatus) || execStatus.GetStatus() != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when JsPrinter is nil, got err=%v", execErr)
	}
}
