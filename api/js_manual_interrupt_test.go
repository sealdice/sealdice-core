package api //nolint:testpackage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"sealdice-core/dice"
)

func TestLegacyJsEndpointsSafeWhenRuntimeStopped(t *testing.T) {
	t.Chdir(t.TempDir())

	previousDice := myDice
	previousDM := dm
	t.Cleanup(func() {
		myDice = previousDice
		dm = previousDM
	})

	testDice := &dice.Dice{
		BaseConfig:     dice.BaseConfig{DataDir: t.TempDir()},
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
	manager := &dice.DiceManager{Dice: testDice}
	token := "test-token"
	manager.AccessTokens.Store(token, true)
	testDice.Parent = manager
	myDice = testDice
	dm = manager

	e := echo.New()

	// 中断后 EventLoop 已停止且 JsPrinter 未就绪时，旧版 jsExec 不应 panic。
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
	if execResp.Result || execResp.Err == "" {
		t.Fatalf("expected controlled error when runtime is stopped, got %+v", execResp)
	}

	// JsPrinter 为 nil 时，旧版 jsGetRecord 不应 panic。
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
		t.Fatalf("expected empty outputs when JsPrinter is nil, got %+v", recordResp.Outputs)
	}
}
