//nolint:testpackage
package dice

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	milky "github.com/Szzrain/Milky-go-sdk"
	"github.com/gorilla/websocket"
	"gopkg.in/yaml.v3"

	"sealdice-core/model"
)

func TestMilkyReconnectMessageStillValidatesAccount(t *testing.T) {
	t.Parallel()
	for _, uin := range []int64{10010, 20020} {
		t.Run(strconv.FormatInt(uin, 10), func(t *testing.T) {
			t.Parallel()
			f := newMilkyGatewayFixture(t)
			f.pa.startMilkySession(f.session, 0)
			f.pa.prepareMilkyTransport(f.session)
			connected := make(chan struct{}, 2)
			f.session.OnConnectionChange = func(s *milky.Session, online bool) {
				f.pa.onMilkyTransportChange(s, online)
				if online {
					connected <- struct{}{}
				}
			}
			accepted := make(chan bool, 1)
			f.session.AddHandler(func(s *milky.Session, _ *milky.ReceiveMessage) {
				accepted <- f.pa.onMilkyMessage(s)
			})
			if err := f.pa.refreshMilkyTransport(f.session, newMilkyLoginClient(time.Second)); err != nil {
				t.Fatal(err)
			}
			<-connected
			if !f.pa.onMilkyMessage(f.session) {
				t.Fatal("verified account rejected a message")
			}
			f.uin.Store(uin)
			_ = (<-f.peers).Close()
			select {
			case <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("SDK did not reconnect")
			}
			peer := <-f.peers
			if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"event_type":"message_receive","data":{"message_scene":"temp","sender_id":12345}}`)); err != nil {
				t.Fatal(err)
			}
			select {
			case handled := <-accepted:
				if handled {
					t.Fatal("unverified account message was accepted")
				}
			case <-time.After(time.Second):
				t.Fatal("message was not delivered")
			}
			// 模拟消息回调先于恢复任务运行；消息不能取消重连后的登录验证。
			assertMilkyState(t, f.pa, StateDisconnected)
			f.startRecovery()
			if uin == 10010 {
				assertMilkyState(t, f.pa, StateConnected)
				if !f.pa.onMilkyMessage(f.session) {
					t.Fatal("account validation did not resume message handling")
				}
			} else {
				assertMilkyState(t, f.pa, StateConnectionFailed)
				if f.pa.onMilkyMessage(f.session) {
					t.Fatal("changed account message was accepted")
				}
			}
			if f.apiCalls.Load() < 2 {
				t.Fatal("reconnected account was never verified")
			}
		})
	}
}

func newMilkyPersistenceDB(t *testing.T) *mockDatabaseOperator {
	t.Helper()
	db, err := newMockDatabaseOperator(filepath.Join(t.TempDir(), "endpoints.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.db.AutoMigrate(&model.EndpointInfo{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func readMilkySavedEndpoint(t *testing.T, d *Dice) *EndPointInfo {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(d.BaseConfig.DataDir, "serve.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		ImSession IMSession `yaml:"imSession"`
	}
	if err := yaml.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.ImSession.EndPoints) != 1 {
		t.Fatalf("saved %d endpoints, want 1", len(saved.ImSession.EndPoints))
	}
	return saved.ImSession.EndPoints[0]
}

func TestMilkyInitialRecoveryPersistsIdentity(t *testing.T) {
	db := newMilkyPersistenceDB(t)
	f := newMilkyGatewayFixture(t)
	d := f.pa.EndPoint.Session.Parent
	d.DBOperator = db
	d.ImSession.EndPoints = []*EndPointInfo{f.pa.EndPoint}
	f.pa.EndPoint.UserID = ""
	f.pa.startMilkySession(f.session, 0)
	f.pa.prepareMilkyTransport(f.session)
	f.apiHealthy.Store(false)
	if err := f.pa.refreshMilkyTransport(f.session, newMilkyLoginClient(time.Second)); err == nil {
		t.Fatal("initial API outage did not fail")
	}
	// 对齐 Serve 的首次失败保存，后台恢复必须自行保存新取得的账号信息。
	d.MarkModified()
	d.Save(false)
	if ep := readMilkySavedEndpoint(t, d); ep.UserID != "" || d.LastUpdatedTime != 0 {
		t.Fatal("initial failure did not save a clean configuration without identity")
	}
	f.apiHealthy.Store(true)
	f.startRecovery()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(d.BaseConfig.DataDir, "serve.yaml"))
		if err == nil && strings.Contains(string(data), "QQ:10010") && strings.Contains(string(data), "MilkyBot") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background recovery did not save the account identity")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.pa.stopMilkySession()
	<-f.done
	ep := readMilkySavedEndpoint(t, d)
	if ep.UserID != "QQ:10010" || ep.Nickname != "MilkyBot" || !ep.Enable {
		t.Fatalf("reloaded endpoint has incorrect identity: %+v", ep.EndPointInfoBase)
	}
}

func TestMilkyYogurtConfig(t *testing.T) {
	const signToken = "issued-\"token\\with{访问Token}"
	const localToken = "local-milky-token"
	for _, mode := range []string{"yogurt", "yogurtNeo"} {
		t.Run(mode, func(t *testing.T) {
			_, pa := newMilkyStartupTestAdapter(t, mode)
			pa.SignToken = signToken
			data := GenerateMilkyConfig(3010, "https://legacy.example", localToken, pa.EndPoint)
			var cfg struct {
				ConfigVersion int
				Protocol      map[string]any
				Milky         struct {
					HTTP struct {
						Host        string
						Port        int
						AccessToken string
					}
				}
			}
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			http := cfg.Milky.HTTP
			p := cfg.Protocol
			if cfg.ConfigVersion != 3 || p["uin"] != float64(10010) || p["version"] != "46494" || p["os"] != "Linux" ||
				http.Host != "127.0.0.1" || http.Port != 3010 || http.AccessToken != localToken {
				t.Fatal("invalid Yogurt protocol or HTTP config")
			}
			if mode == "yogurt" {
				if p["signApiUrl"] != "https://legacy.example" || p["pcLagrangeSignToken"] != "placeholder" || p["pcSignProvider"] != nil {
					t.Fatal("legacy signing configuration changed")
				}
			} else if p["signApiUrl"] != "https://sealsignv4.sealdice.com/v2/sign" || p["pcLagrangeSignToken"] != signToken ||
				p["pcSignProvider"] != "v2" || p["autoRenewSession"] != true || p["signApiHttpProxy"] != "" || p["androidUseLegacySign"] != false {
				t.Fatal("invalid Yogurt Neo signing configuration")
			}
			public, err := json.Marshal(pa.EndPoint)
			if err != nil || strings.Contains(string(public), "issued-") {
				t.Fatal("signature token must not be serialized to endpoint JSON")
			}
		})
	}
}

func TestMilkyExpiredQRCodeReportsFailure(t *testing.T) {
	clientSource, err := filepath.Abs("testdata/milky-client/main.go")
	if err != nil {
		t.Fatal(err)
	}
	clientDir := t.TempDir()
	executable := filepath.Join(clientDir, "client")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	if output, buildErr := exec.CommandContext(t.Context(), "go", "build", "-o", executable, clientSource).CombinedOutput(); buildErr != nil {
		t.Fatalf("build test client: %v\n%s", buildErr, output)
	}
	clientData, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(clientDir, "milky"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(clientDir)
	for _, mode := range []string{"yogurt", "yogurtNeo", "lagrangeV2"} {
		t.Run(mode, func(t *testing.T) {
			name := mode
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			if err := os.WriteFile(filepath.Join(clientDir, "milky", name), clientData, 0o755); err != nil {
				t.Fatal(err)
			}
			db := newMilkyPersistenceDB(t)
			d, pa := newMilkyStartupTestAdapter(t, mode)
			if mode == "yogurtNeo" {
				pa.SignToken = "issued-token"
			}
			d.Parent = &DiceManager{}
			d.DBOperator = db
			d.ImSession.EndPoints = []*EndPointInfo{pa.EndPoint}
			ServeMilkyBuiltIn(d, pa.EndPoint)
			t.Cleanup(func() { BuiltinMilkyClientKill(d, pa.EndPoint) })
			deadline := time.Now().Add(5 * time.Second)
			for {
				pa.lifecycleMu.Lock()
				process, done := pa.MilkyProcess, pa.processDone
				pa.lifecycleMu.Unlock()
				if process != nil {
					command := "expire"
					if mode == "yogurtNeo" {
						command = "expire-neo"
						if len(process.Env) != 0 {
							t.Fatal("Yogurt Neo must not require launcher environment variables")
						}
					} else if len(process.Env) != 1 || !strings.HasPrefix(process.Env[0], "APP_LAUNCHER_SIG=") {
						t.Fatal("missing legacy launcher signature")
					}
					if _, err := fmt.Fprintln(process.StdIn, command); err != nil {
						t.Fatal(err)
					}
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Fatal("expired client did not exit")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("test client did not start")
				}
				time.Sleep(time.Millisecond)
			}
			assertMilkyState(t, pa, StateConnectionFailed)
			if pa.BuiltInLoginState != MilkyLoginStateFailed || pa.MilkyProcess != nil || pa.sessionActive {
				t.Fatal("expired client retained login or process state")
			}
			ep := readMilkySavedEndpoint(t, d)
			if ep.State != StateConnectionFailed {
				t.Fatalf("saved endpoint state = %v, want failed", ep.State)
			}
			saved := ep.Adapter.(*PlatformAdapterMilky)
			if saved.BuiltInMode != mode || saved.SignToken != pa.SignToken || saved.Token == "" || saved.Token == saved.SignToken {
				t.Fatal("failed to persist the client mode and independent signing and Milky tokens")
			}
		})
	}
}
