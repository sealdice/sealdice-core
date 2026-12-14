package api //nolint:testpackage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"sealdice-core/dice"
)

func TestLegacyJsEndpointsSafeWhenStartupSkipped(t *testing.T) {
	t.Chdir(t.TempDir())
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir scripts: %v", err)
	}

	previousDice := myDice
	previousDM := dm
	t.Cleanup(func() {
		myDice = previousDice
		dm = previousDM
	})

	testDice := &dice.Dice{
		BaseConfig:     dice.BaseConfig{DataDir: dataDir},
		Config:         dice.NewConfig(nil),
		Logger:         zap.NewNop().Sugar(),
		ImSession:      &dice.IMSession{ServiceAtNew: new(dice.SyncMap[string, *dice.GroupInfo])},
		DirtyGroups:    new(dice.SyncMap[string, int64]),
		AttrsManager:   &dice.AttrsManager{},
		ExtLoopManager: dice.NewJsLoopManager(),
		ExtRegistry:    new(dice.SyncMap[string, *dice.ExtInfo]),
		JsExtRegistry:  new(dice.SyncMap[string, *dice.ExtInfo]),
	}
	testDice.Config.JsEnable = true
	testDice.SkipJSOnStartup = true
	manager := &dice.DiceManager{
		Dice:            testDice,
		SkipJSOnStartup: true,
	}
	token := "test-token"
	manager.AccessTokens.Store(token, true)
	testDice.Parent = manager
	myDice = testDice
	dm = manager

	testDice.ApplyJsStartupSkip()

	e := echo.New()

	// 1. --skip-js 状态下调用旧版 jsExec 不应 panic，应返回明确提示。
	execReq := httptest.NewRequest(http.MethodPost, "/sd-api/js/execute", strings.NewReader(`{"value":"1+1"}`))
	execReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	execReq.Header.Set("Token", token)
	execRec := httptest.NewRecorder()
	if err := jsExec(e.NewContext(execReq, execRec)); err != nil {
		t.Fatalf("jsExec() error = %v", err)
	}
	if execRec.Code != http.StatusOK {
		t.Fatalf("jsExec status = %d, body = %s", execRec.Code, execRec.Body.String())
	}
	var execResp struct {
		Result bool   `json:"result"`
		Err    string `json:"err"`
	}
	if err := json.Unmarshal(execRec.Body.Bytes(), &execResp); err != nil {
		t.Fatalf("unmarshal jsExec response: %v", err)
	}
	if execResp.Result {
		t.Fatalf("expected result=false while startup skipped, got %+v", execResp)
	}
	if !strings.Contains(execResp.Err, "--skip-js") {
		t.Fatalf("expected --skip-js hint in err, got %q", execResp.Err)
	}

	// 2. --skip-js 状态下调用旧版 jsGetRecord 不应 panic，应返回空输出列表。
	recReq := httptest.NewRequest(http.MethodGet, "/sd-api/js/get_record", nil)
	recReq.Header.Set("Token", token)
	recRec := httptest.NewRecorder()
	if err := jsGetRecord(e.NewContext(recReq, recRec)); err != nil {
		t.Fatalf("jsGetRecord() error = %v", err)
	}
	if recRec.Code != http.StatusOK {
		t.Fatalf("jsGetRecord status = %d, body = %s", recRec.Code, recRec.Body.String())
	}
	var recordResp struct {
		Outputs []string `json:"outputs"`
	}
	if err := json.Unmarshal(recRec.Body.Bytes(), &recordResp); err != nil {
		t.Fatalf("unmarshal jsGetRecord response: %v", err)
	}
	if len(recordResp.Outputs) != 0 {
		t.Fatalf("expected empty outputs while startup skipped, got %+v", recordResp.Outputs)
	}

	// 3. 即使未处于 startupSkipped，但运行时尚未初始化（loop/printer 为 nil），也不应 panic。
	testDice.JsShutdown()
	testDice.Config.JsEnable = true
	testDice.JsPrinter = nil
	execReq2 := httptest.NewRequest(http.MethodPost, "/sd-api/js/execute", strings.NewReader(`{"value":"1+1"}`))
	execReq2.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	execReq2.Header.Set("Token", token)
	execRec2 := httptest.NewRecorder()
	if err := jsExec(e.NewContext(execReq2, execRec2)); err != nil {
		t.Fatalf("jsExec() with nil runtime error = %v", err)
	}
	var execResp2 struct {
		Result bool   `json:"result"`
		Err    string `json:"err"`
	}
	if err := json.Unmarshal(execRec2.Body.Bytes(), &execResp2); err != nil {
		t.Fatalf("unmarshal jsExec2 response: %v", err)
	}
	if execResp2.Result || execResp2.Err == "" {
		t.Fatalf("expected controlled error with nil runtime, got %+v", execResp2)
	}
}
