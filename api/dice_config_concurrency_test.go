package api //nolint:testpackage

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"sealdice-core/api/v2/basesetting"
	"sealdice-core/dice"
)

// 旧版端点保存整份配置时，不能覆盖同时由 V2 设置写入的其他字段。
func TestDiceConfigSetPreservesConcurrentV2SettingUpdate(t *testing.T) {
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
	testDice.Parent = manager
	token := "test-token"
	manager.AccessTokens.Store(token, true)
	myDice = testDice
	dm = manager
	service := basesetting.NewService(manager)

	e := echo.New()
	for i := range 30 {
		execLimit := strconv.Itoa(10 + i)
		deckLimit := strconv.FormatInt(int64(700+i), 10)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			patch := execLimit
			if _, err := service.SetValue(t.Context(), &basesetting.BaseSettingUpdateReq{
				Body: basesetting.BaseSettingPatch{MaxExecuteTime: &patch},
			}); err != nil {
				t.Errorf("V2 SetValue round %d: %v", i, err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			for {
				req := httptest.NewRequest(http.MethodPost, "/sd-api/configs/dice",
					strings.NewReader(fmt.Sprintf(`{"maxDeckDrawCount":%q}`, deckLimit)))
				req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				req.Header.Set("Token", token)
				rec := httptest.NewRecorder()
				if err := DiceConfigSet(e.NewContext(req, rec)); err != nil {
					t.Errorf("legacy DiceConfigSet round %d: %v", i, err)
					return
				}
				if rec.Code == http.StatusConflict {
					continue
				}
				if rec.Code != http.StatusOK {
					t.Errorf("legacy DiceConfigSet round %d: status %d, body %s", i, rec.Code, rec.Body.String())
				}
				return
			}
		}()
		close(start)
		wg.Wait()

		config := testDice.ConfigSnapshot()
		if config.MaxDeckDrawCount != int64(700+i) {
			t.Fatalf("round %d: MaxDeckDrawCount = %d, want %d", i, config.MaxDeckDrawCount, 700+i)
		}
		if config.MaxExecuteTime != int64(10+i) {
			t.Fatalf("round %d: MaxExecuteTime = %d, want %d", i, config.MaxExecuteTime, 10+i)
		}
	}
}
