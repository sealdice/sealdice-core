package api //nolint:testpackage

import (
	"crypto/pbkdf2"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humaecho"
	"github.com/labstack/echo/v4"
	"gopkg.in/yaml.v3"

	apiv2 "sealdice-core/api/v2"
	"sealdice-core/dice"
)

const (
	loginV1 = "/sd-api/signin"
	loginV2 = "/sd-api/v2/base/login"
)

func newUIAuthServer(t *testing.T) (*echo.Echo, *dice.DiceManager) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.Mkdir("data", 0o700); err != nil {
		t.Fatal(err)
	}
	oldDice, oldManager := myDice, dm
	t.Cleanup(func() { myDice, dm = oldDice, oldManager })
	manager := &dice.DiceManager{UIPasswordSalt: "test-salt", Dice: &dice.Dice{}}
	manager.Dice.Parent = manager
	manager.AccessTokens.Store("old-token", true)
	app := echo.New()
	apiv2.InitV2Router(humaecho.New(app, huma.DefaultConfig("test", "1")), manager)
	BindV1(app, manager)
	return app, manager
}

func uiHash(t *testing.T, password string) string {
	t.Helper()
	key, err := pbkdf2.Key(sha512.New, password, []byte("test-salt"), 1000, 32)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(append([]byte("v01test-salt\x00\x03\xe8"), key...))
}

func uiRequest(app http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Token", token)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

func TestUIRequiresPasswordBeforeManagement(t *testing.T) {
	app, manager := newUIAuthServer(t)
	for _, path := range []string{loginV1, loginV2} {
		rec := uiRequest(app, "GET", path+"/salt", "", "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"mode":"setup"`) {
			t.Fatalf("%s/salt: %d %s", path, rec.Code, rec.Body.String())
		}
		for _, hash := range []string{"", "defaultSignin", "------", uiHash(t, "")} {
			body := fmt.Sprintf(`{"password":%q,"setupPassword":true}`, hash)
			if rec := uiRequest(app, "POST", path, body, ""); rec.Code != 400 {
				t.Fatalf("%s accepted invalid initial password: %d", path, rec.Code)
			}
		}
		if rec := uiRequest(app, "POST", path, `{"password":"defaultSignin"}`, ""); rec.Code != 403 {
			t.Fatalf("%s default login: %d", path, rec.Code)
		}
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/sd-api/hello", 403},
		{"POST", "/sd-api/dice/config/set", 403},
		{"POST", "/sd-api/dice/upload_to_upgrade", 403},
		{"GET", "/sd-api/baseInfo", 403},
		{"GET", "/sd-api/v2/config/advanced", 401},
		{"PUT", "/sd-api/v2/base-setting/value", 401},
		{"POST", "/sd-api/v2/base-setting/upgrade", 401},
	} {
		if rec := uiRequest(app, tc.method, tc.path, "{}", "old-token"); rec.Code != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.path, rec.Code, tc.status)
		}
	}
	if manager.UIPasswordHash != "" || manager.AccessTokens.Len() != 1 {
		t.Fatal("rejected requests changed credentials")
	}
}

func TestUIPublicInfoOmitsManagementDetails(t *testing.T) {
	app, manager := newUIAuthServer(t)
	d := manager.Dice
	d.ImSession = &dice.IMSession{Parent: d}
	d.TextMapRaw = dice.TextTemplateWithWeightDict{"核心": {"骰子名字": {{"海豹测试", 1}}}}
	d.GenerateTextMap()
	for _, tc := range []struct{ path, publicKey, publicValue, privateKey string }{
		{"/sd-api/preInfo", "extraTitle", "海豹测试", "testMode"},
		{"/sd-api/v2/base/overview", "extraTitle", "海豹测试", "runtime"},
		{"/sd-api/v2/base/health", "status", "ok", "initialized"},
	} {
		read := func(token string) map[string]any {
			t.Helper()
			rec := uiRequest(app, "GET", tc.path, "", token)
			var fields map[string]any
			if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(rec.Body.Bytes(), &fields) != nil {
				t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
			}
			if item, ok := fields["item"].(map[string]any); ok {
				return item
			}
			return fields
		}
		manager.UIPasswordHash = ""
		for _, token := range []string{"", "old-token"} {
			if fields := read(token); len(fields) != 1 || fields[tc.publicKey] != tc.publicValue {
				t.Fatalf("%s before setup: %v", tc.path, fields)
			}
		}
		manager.UIPasswordHash = "configured"
		if fields := read(""); len(fields) != 1 || fields[tc.publicKey] != tc.publicValue {
			t.Fatalf("%s before login: %v", tc.path, fields)
		}
		if fields := read("old-token"); fields[tc.privateKey] == nil {
			t.Fatalf("%s after login: %v", tc.path, fields)
		}
	}
}

func TestUISetupOnceAcrossAPIs(t *testing.T) {
	app, manager := newUIAuthServer(t)
	hash := uiHash(t, "first password")
	body := fmt.Sprintf(`{"password":%q,"setupPassword":true}`, hash)
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, path := range []string{loginV1, loginV2} {
		go func() { results <- uiRequest(app, "POST", path, body, "") }()
	}
	first, second := <-results, <-results
	if second.Code == 200 {
		first, second = second, first
	}
	if first.Code != 200 || second.Code != 409 {
		t.Fatalf("concurrent setup returned %d and %d, want one success and one conflict", first.Code, second.Code)
	}
	var login struct {
		Token string
		Item  struct{ Token string }
	}
	if err := json.Unmarshal(first.Body.Bytes(), &login); err != nil {
		t.Fatal(err)
	}
	token := login.Token
	if token == "" {
		token = login.Item.Token
	}
	if !manager.IsUIAuthorized(token) || manager.IsUIAuthorized("old-token") {
		t.Fatal("setup must replace all old sessions")
	}
	data, err := os.ReadFile("data/dice.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var saved dice.Configs
	if err := yaml.Unmarshal(data, &saved); err != nil || saved.UIPasswordHash != hash ||
		saved.UIPasswordSalt != "test-salt" || len(saved.AccessTokens) != 1 || saved.AccessTokens[0] != token {
		t.Fatal("setup did not persist the new credentials")
	}
	manager.SkipUIPasswordCheck = true
	for _, path := range []string{loginV1, loginV2} {
		if rec := uiRequest(app, "POST", path, `{"password":"defaultSignin"}`, ""); rec.Code == 200 {
			t.Fatalf("%s skip flag bypassed an existing password", path)
		}
		if rec := uiRequest(app, "POST", path, fmt.Sprintf(`{"password":%q}`, hash), ""); rec.Code != 200 {
			t.Fatalf("%s password login: %d", path, rec.Code)
		}
	}
}

func TestUISkipOnlyAppliesToCurrentProcess(t *testing.T) {
	app, manager := newUIAuthServer(t)
	manager.SkipUIPasswordCheck = true
	for _, path := range []string{loginV1, loginV2} {
		status := uiRequest(app, "GET", path+"/salt", "", "")
		if !strings.Contains(status.Body.String(), `"mode":"passwordless"`) {
			t.Fatalf("%s/salt: %s", path, status.Body.String())
		}
		if rec := uiRequest(app, "POST", path, `{"password":"defaultSignin"}`, ""); rec.Code != 200 {
			t.Fatalf("%s passwordless login: %d", path, rec.Code)
		}
	}
	restarted := &dice.DiceManager{}
	restarted.LoadDice()
	defer restarted.Cron.Stop()
	if restarted.UILoginMode() != dice.UILoginSetup || restarted.IsUIAuthorized("old-token") {
		t.Fatal("restarting without the flag must require setup")
	}
}

func TestUISettingsEndPasswordlessAccess(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{"POST", "/sd-api/dice/config/set"},
		{"PUT", "/sd-api/v2/base-setting/value"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			app, manager := newUIAuthServer(t)
			manager.SkipUIPasswordCheck = true
			revoked := manager.WatchUISession("old-token")
			hash := uiHash(t, "configured from settings")
			body := fmt.Sprintf(`{"uiPassword":%q}`, hash)
			rec := uiRequest(app, tc.method, tc.path, body, "old-token")
			if rec.Code != 200 || manager.UILoginMode() != dice.UILoginPassword || manager.IsUIAuthorized("old-token") {
				t.Fatalf("password change did not end passwordless access: %d %s", rec.Code, rec.Body.String())
			}
			select {
			case <-revoked:
			default:
				t.Fatal("password change did not disconnect active streams")
			}
			token, err := manager.LoginUI(hash, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, placeholder := range []string{"", "------"} {
				body := fmt.Sprintf(`{"uiPassword":%q}`, placeholder)
				rec := uiRequest(app, tc.method, tc.path, body, token)
				if rec.Code != 200 || manager.UIPasswordHash != hash || !manager.IsUIAuthorized(token) {
					t.Fatalf("unchanged password altered login state: %d %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestUISettingsFailureKeepsPreviousSettings(t *testing.T) {
	app, manager := newUIAuthServer(t)
	manager.UIPasswordHash = "existing"
	manager.ServeAddress = "127.0.0.1:3211"
	manager.SetTrayTooltip("old")
	d := manager.Dice
	d.CommandPrefix = []string{"."}
	d.Config.FriendAddComment = "old"
	// 让通过密码校验的请求在替换配置文件时失败。
	if err := os.Mkdir("data/dice.yaml", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		hash   string
		status int
	}{
		{"invalid", http.StatusBadRequest},
		{uiHash(t, "changed"), http.StatusInternalServerError},
	} {
		body := fmt.Sprintf(`{"uiPassword":%q,"commandPrefix":["!"],"friendAddComment":"new","serveAddress":":3212","trayTooltip":"new"}`, tc.hash)
		for _, route := range []struct{ method, path string }{
			{"POST", "/sd-api/dice/config/set"},
			{"PUT", "/sd-api/v2/base-setting/value"},
		} {
			rec := uiRequest(app, route.method, route.path, body, "old-token")
			if rec.Code != tc.status {
				t.Fatalf("%s: status %d, want %d", route.path, rec.Code, tc.status)
			}
			if d.Config.FriendAddComment != "old" || len(d.CommandPrefix) != 1 || d.CommandPrefix[0] != "." ||
				manager.ServeAddress != "127.0.0.1:3211" || manager.GetTrayTooltip() != "old" ||
				manager.UIPasswordHash != "existing" || !manager.IsUIAuthorized("old-token") {
				t.Fatalf("%s: rejected update changed settings or credentials", route.path)
			}
		}
	}
}

func TestUISetupWriteFailureKeepsBackendLocked(t *testing.T) {
	app, manager := newUIAuthServer(t)
	if err := os.Mkdir("data/dice.yaml", 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"password":%q,"setupPassword":true}`, uiHash(t, "new"))
	for _, path := range []string{loginV1, loginV2} {
		if rec := uiRequest(app, "POST", path, body, ""); rec.Code != 500 {
			t.Fatalf("%s write failure: %d", path, rec.Code)
		}
	}
	if manager.UILoginMode() != dice.UILoginSetup || manager.AccessTokens.Len() != 1 || manager.IsUIAuthorized("old-token") {
		t.Fatal("failed write activated a password or a session")
	}
}
