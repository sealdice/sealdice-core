//nolint:testpackage
package dice

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	milky "github.com/Szzrain/Milky-go-sdk"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/yaml.v3"

	"sealdice-core/model"
	"sealdice-core/utils/procs"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) Sync() error {
	return nil
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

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

var (
	testMilkyClientOnce sync.Once
	testMilkyClientData []byte
	errTestMilkyClient  error
)

func loadTestMilkyClientBinary(t *testing.T) []byte {
	t.Helper()
	testMilkyClientOnce.Do(func() {
		clientSource, err := filepath.Abs("testdata/milky-client/main.go")
		if err != nil {
			errTestMilkyClient = err
			return
		}
		executable := filepath.Join(t.TempDir(), "client")
		if runtime.GOOS == "windows" {
			executable += ".exe"
		}
		if output, buildErr := exec.Command("go", "build", "-o", executable, clientSource).CombinedOutput(); buildErr != nil {
			errTestMilkyClient = fmt.Errorf("build test client: %w\n%s", buildErr, output)
			return
		}
		testMilkyClientData, errTestMilkyClient = os.ReadFile(executable)
	})
	if errTestMilkyClient != nil {
		t.Fatal(errTestMilkyClient)
	}
	return testMilkyClientData
}

func startTestMilkyBuiltin(t *testing.T, mode string) (*Dice, *PlatformAdapterMilky, *procs.Process, chan struct{}) {
	t.Helper()
	clientData := loadTestMilkyClientBinary(t)
	clientDir := t.TempDir()
	milkyDir := filepath.Join(clientDir, "milky")
	if err := os.Mkdir(milkyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := mode
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(milkyDir, name), clientData, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(clientDir)

	db := newMilkyPersistenceDB(t)
	d, pa := newMilkyStartupTestAdapter(t, mode)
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
			return d, pa, process, done
		}
		if time.Now().After(deadline) {
			t.Fatal("test client did not start")
		}
		time.Sleep(time.Millisecond)
	}
}

func installTestZapLogger(t *testing.T) *syncLogBuffer {
	t.Helper()
	buf := &syncLogBuffer{}
	encoderCfg := zap.NewProductionEncoderConfig()
	encoderCfg.EncodeTime = zapcore.ISO8601TimeEncoder
	encoderCfg.EncodeLevel = zapcore.CapitalLevelEncoder
	core := zapcore.NewCore(zapcore.NewConsoleEncoder(encoderCfg), buf, zapcore.DebugLevel)
	testLogger := zap.New(core, zap.AddCaller(), zap.AddStacktrace(zap.ErrorLevel))
	restore := zap.ReplaceGlobals(testLogger)
	t.Cleanup(restore)
	return buf
}

func TestMilkyExpiredQRCodeReportsFailure(t *testing.T) {
	for _, mode := range []string{"yogurt", "lagrangeV2"} {
		t.Run(mode, func(t *testing.T) {
			d, pa, process, done := startTestMilkyBuiltin(t, mode)
			if _, err := fmt.Fprintln(process.StdIn, "expire"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("expired client did not exit")
			}
			assertMilkyState(t, pa, StateConnectionFailed)
			if pa.BuiltInLoginState != MilkyLoginStateFailed || pa.MilkyProcess != nil || pa.sessionActive {
				t.Fatal("expired client retained login or process state")
			}
			if ep := readMilkySavedEndpoint(t, d); ep.State != StateConnectionFailed {
				t.Fatalf("saved endpoint state = %v, want failed", ep.State)
			}
		})
	}
}

func TestMilkyYogurtQRCodeExpiryLogsCleanly(t *testing.T) {
	for _, cmd := range []string{"expire-yogurt", "expire-yogurt-stderr-only", "expire-yogurt-exit"} {
		t.Run(cmd, func(t *testing.T) {
			logBuf := installTestZapLogger(t)
			d, pa, process, done := startTestMilkyBuiltin(t, "yogurt")
			if _, err := fmt.Fprintln(process.StdIn, cmd); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("expired yogurt client did not exit")
			}

			assertMilkyState(t, pa, StateConnectionFailed)
			if ep := readMilkySavedEndpoint(t, d); ep.State != StateConnectionFailed {
				t.Fatalf("saved endpoint state = %v, want failed", ep.State)
			}
			logs := logBuf.String()
			if count := strings.Count(logs, "Milky 二维码过期，登录失败"); count != 1 {
				t.Fatalf("expected 1 qr expiry log, got %d:\n%s", count, logs)
			}
			if !strings.Contains(logs, "Milky 进程已停止（二维码过期）") {
				t.Fatalf("expected clean stop log after qr expiry:\n%s", logs)
			}
			for _, forbidden := range []string{
				"Milky 进程异常退出",
				"\tERROR\t",
				"Uncaught Kotlin exception:",
				"kotlin.IllegalStateException",
				"invokeSuspend",
				"sealdice-core/utils/procs",
			} {
				if strings.Contains(logs, forbidden) {
					t.Fatalf("unexpected %q in logs:\n%s", forbidden, logs)
				}
			}
		})
	}
}

func TestMilkyBuiltinStderrOmitsGoStacktrace(t *testing.T) {
	logBuf := installTestZapLogger(t)
	d, pa, process, _ := startTestMilkyBuiltin(t, "yogurt")
	if _, err := fmt.Fprintln(process.StdIn, "stderr-error"); err != nil {
		t.Fatal(err)
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logBuf.String(), "Milky Internal: real stderr failure line 2") {
		if time.Now().After(waitDeadline) {
			t.Fatalf("stderr lines were not logged:\n%s", logBuf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	BuiltinMilkyClientKill(d, pa.EndPoint)

	logs := logBuf.String()
	for _, required := range []string{
		"\tERROR\t",
		"Milky Internal: real stderr failure line 1",
		"Milky Internal: real stderr failure line 2",
		"Milky 进程已停止",
	} {
		if !strings.Contains(logs, required) {
			t.Fatalf("expected %q in logs:\n%s", required, logs)
		}
	}
	for _, forbidden := range []string{
		"sealdice-core/utils/procs",
		"ServeMilkyBuiltIn",
		"Milky 进程异常退出",
	} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("unexpected %q in logs:\n%s", forbidden, logs)
		}
	}
}
