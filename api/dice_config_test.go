package api //nolint:testpackage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"sealdice-core/dice"
)

func TestDiceConfigSetAcceptsCRNGRandomMode(t *testing.T) {
	t.Chdir(t.TempDir())

	previousDice := myDice
	previousDM := dm
	t.Cleanup(func() {
		myDice = previousDice
		dm = previousDM
	})

	testDice := &dice.Dice{
		BaseConfig: dice.BaseConfig{DataDir: "."},
		Config:     dice.NewConfig(nil),
		Logger:     zap.NewNop().Sugar(),
	}
	manager := &dice.DiceManager{
		Dice:        testDice,
		JustForTest: true,
	}
	token := "test-token"
	manager.AccessTokens.Store(token, true)
	testDice.Parent = manager
	myDice = testDice
	dm = manager

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/sd-api/configs/dice", strings.NewReader(`{"diceRandomMode":"crng"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("Token", token)
	rec := httptest.NewRecorder()

	if err := DiceConfigSet(e.NewContext(req, rec)); err != nil {
		t.Fatalf("DiceConfigSet() error = %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := testDice.Config.DiceRandomMode; got != string(dice.DiceRandomModeCRNG) {
		t.Fatalf("DiceRandomMode = %q, want %q", got, dice.DiceRandomModeCRNG)
	}

	// GM 未启用时旧版端点必须拒绝，避免保存 gm 后运行时静默回退。
	gmReq := httptest.NewRequest(http.MethodPost, "/sd-api/configs/dice", strings.NewReader(`{"diceRandomMode":"gm"}`))
	gmReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	gmReq.Header.Set("Token", token)
	gmRec := httptest.NewRecorder()
	if err := DiceConfigSet(e.NewContext(gmReq, gmRec)); err != nil {
		t.Fatalf("DiceConfigSet(gm) error = %v", err)
	}
	if gmRec.Code != http.StatusBadRequest {
		t.Fatalf("gm status = %d, body = %s", gmRec.Code, gmRec.Body.String())
	}
	if got := testDice.Config.DiceRandomMode; got == string(dice.DiceRandomModeGM) {
		t.Fatal("legacy endpoint saved gm while GM source is disabled")
	}

	deckReq := httptest.NewRequest(http.MethodPost, "/sd-api/configs/dice", strings.NewReader(`{"maxDeckDrawCount":"23"}`))
	deckReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	deckReq.Header.Set("Token", token)
	deckRec := httptest.NewRecorder()
	if err := DiceConfigSet(e.NewContext(deckReq, deckRec)); err != nil {
		t.Fatalf("DiceConfigSet(maxDeckDrawCount) error = %v", err)
	}
	if deckRec.Code != http.StatusOK {
		t.Fatalf("deck limit status = %d, body = %s", deckRec.Code, deckRec.Body.String())
	}
	if got := testDice.Config.MaxDeckDrawCount; got != 23 {
		t.Fatalf("MaxDeckDrawCount = %d, want 23", got)
	}
}
