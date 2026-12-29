package dice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"sealdice-core/logger"
	"sealdice-core/utils/procs"
)

var defaultLagrangeV2Config = `{
    "$schema": "https://raw.githubusercontent.com/LagrangeDev/LagrangeV2/refs/heads/main/Lagrange.Milky/Resources/appsettings_schema.json",
    "Logging": {
        "LogLevel": {
            "Default": "Information",
        },
    },
    "Core": {
        // "Server": {
        //     Whether to automatically reconnect to the server
        //     "AutoReconnect": true,

        //     Whether to use IPv6 to connect to the server
        //     "UseIPv6Network": false,

        //     Whether to automatically select the fastest server
        //     "GetOptimumServer": true,
        // },
        "Signer": {
            // Signer URL
            "Url": "{NTSignServer地址}",

            // Signer token
            // "Token": null

            // Proxy for connect signer
            // only supports Http proxy
            // "ProxyUrl": null,
        },
        "Login": {
            // Account uin
            // If the Uin is inconsistent with the actual login account, quick login will not be possible
            "Uin": {账号UIN},
            
            // Account password
            // Set to null to login via QrCode
            // "Password": null,

            // Device Name
            // Only valid when logging in without Keystore
            "DeviceName": "Ubuntu 22.04",

            // Whether to try to log in automatically after disconnection
            // "AutoReLogin": true,

            // Whether to use ASCII compatible QrCode
            // "CompatibleQrCode": false,

            // Whether to use the online validating parser provided by the mysterious person
            // "UseOnlineCaptchaResolver": true,
        },
    },
    "Milky": {
        // The host that Milky service listens on
        // Look https://learn.microsoft.com/zh-cn/dotnet/fundamentals/runtime-libraries/system-net-httplistener
        // If you use * to expose your data to all networks, please ensure proper security settings
        // e.g. setting a access token, configuring a firewall
        "Host": "127.0.0.1",

        // The port that the Milky service listens on
        "Port": {WS端口},

        // The path prefix that Milky service listens on
        // "Prefix": "/",

        // Token for verification, Set to null to disable
        "AccessToken": "{访问Token}",

        // Whether to enable WebSocket service
        // "EnabledWebSocket": true,

        // Set to null to disable the WebHook service
        // "WebHook": null, // Default
        // "WebHook": {
        //     // WebHook Target URL
        //     "Url": "http://127.0.0.1:3001/webhook"
        // }

        // "Message": {
        //     // Whether to ignore messages sent by Bot
        //     "IgnoreBotMessage": false,
        //     "Cache": {
        //         "Policy": "LRU",
        //         // Maximum cache capacity
        //         "Capacity": 1000,
        //     },
        // },
    },
}
`

const MilkyModeYogurtNeo = "yogurtNeo"

var milkyBuiltinClients = map[string]struct {
	configFile string
	qrCode     string
	online     string
	expired    string
}{
	"lagrangeV2": {
		configFile: "appsettings.jsonc",
		qrCode:     "Fetch QrCode Success",
		online:     "successfully logged in",
		expired:    "QrCode State: CodeExpired",
	},
	"yogurt": {
		configFile: "config.json",
		qrCode:     "二维码文件已保存",
		online:     "已上线",
		expired:    "二维码已过期",
	},
	MilkyModeYogurtNeo: {
		configFile: "config.json",
		qrCode:     "二维码文件已保存",
		online:     "登录成功：uin=",
		expired:    "QR code expired",
	},
}

var SealSignV3Url = ``

type AddMilkyEcho struct {
	Token       string
	SignToken   string
	WsGateway   string
	RestGateway string
	BuiltInMode string
}

// NewBuiltinMilkyOptions 在创建、编辑和启动时统一校验内置客户端及其签名凭据。
func NewBuiltinMilkyOptions(mode, signToken string) (AddMilkyEcho, error) {
	if _, ok := milkyBuiltinClients[mode]; !ok {
		return AddMilkyEcho{}, errors.New("不支持的内置 Milky 模式")
	}
	opts := AddMilkyEcho{BuiltInMode: mode}
	if mode == MilkyModeYogurtNeo {
		opts.SignToken = strings.TrimSpace(signToken)
		if opts.SignToken == "" {
			return AddMilkyEcho{}, errors.New("请先在 sealsignv4.sealdice.com 注册并填写 Yogurt Neo 签名 Token")
		}
	}
	return opts, nil
}

func NewMilkyConnItem(v AddMilkyEcho) *EndPointInfo {
	conn := new(EndPointInfo)
	conn.ID = uuid.New().String()
	conn.Platform = "QQ"
	conn.ProtocolType = "milky"
	conn.Enable = false
	conn.RelWorkDir = "extra/milky-" + conn.ID
	conn.Adapter = &PlatformAdapterMilky{
		EndPoint:    conn,
		Token:       v.Token,
		SignToken:   v.SignToken,
		WsGateway:   v.WsGateway,
		RestGateway: v.RestGateway,
		BuiltInMode: v.BuiltInMode,
	}
	return conn
}

func ServeMilky(d *Dice, ep *EndPointInfo) {
	defer CrashLog()
	if ep.Platform == "QQ" {
		conn := ep.Adapter.(*PlatformAdapterMilky)
		ep.BindRuntime(d.ImSession)
		d.Logger.Infof("Milky 尝试连接")
		if conn.Serve() != 0 {
			d.Logger.Errorf("连接Milky失败")
			ep.State = 3
			d.LastUpdatedTime = time.Now().Unix()
			d.Save(false)
		}
	}
}

func BuiltinMilkyClientKill(dice *Dice, conn *EndPointInfo) {
	defer func() {
		if r := recover(); r != nil {
			dice.Logger.Error("内置 Milky 客户端清理报错: ", r)
		}
	}()
	pa, ok := conn.Adapter.(*PlatformAdapterMilky)
	if !ok {
		return
	}
	if pa.BuiltInMode == "" {
		return
	}
	process, done := pa.detachMilkyProcess()
	pa.stopMilkySession()
	if process != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := process.Stop()
		if err != nil {
			dice.Logger.Error("停止 Milky 进程失败: ", err)
		}
		// Wait 由启动协程独占，避免两个协程同时回收同一个子进程。
		select {
		case <-done:
		case <-ctx.Done():
			dice.Logger.Error("Milky 进程未能在 5 秒内退出，可能需要手动结束")
		}
	}
}

func ServeMilkyBuiltIn(d *Dice, ep *EndPointInfo) {
	defer CrashLog()
	if d.ContainerMode {
		d.Logger.Warnf("当前处于容器模式，Milky 内置版本不可用")
		ep.State = 3
		d.LastUpdatedTime = time.Now().Unix()
		d.Save(false)
		return
	}
	uin, err := strconv.ParseInt(ExtractQQUserID(ep.UserID), 10, 64)
	if err != nil {
		d.Logger.Errorf("解析QQ号失败: %s", ep.UserID)
		ep.State = 3
		d.LastUpdatedTime = time.Now().Unix()
		d.Save(false)
		return
	}
	conn := ep.Adapter.(*PlatformAdapterMilky)
	pa := conn
	BuiltinMilkyClientKill(d, ep)
	generation, done := pa.beginMilkyProcess()
	runOwnsDone := false
	defer func() {
		if !runOwnsDone && pa.abortMilkyProcessSetup(generation, done) {
			d.LastUpdatedTime = time.Now().Unix()
			d.Save(false)
		}
	}()
	doServe := func() {
		if ep.Platform == "QQ" && pa.isCurrentMilkyProcess(generation) {
			d.Logger.Infof("Milky 尝试连接")
			if conn.serveMilky(generation) != 0 && pa.failMilkyProcessStart(generation) {
				d.Logger.Errorf("连接Milky失败")
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)
				BuiltinMilkyClientKill(d, ep)
			}
		}
	}
	ep.BindRuntime(d.ImSession)
	log := zap.S().Named(logger.LogKeyAdapter)

	opts, err := NewBuiltinMilkyOptions(pa.BuiltInMode, pa.SignToken)
	if err != nil {
		log.Error(err)
		return
	}
	client := milkyBuiltinClients[opts.BuiltInMode]
	workDir := filepath.Join(d.BaseConfig.DataDir, ep.RelWorkDir)
	diceWorkdir, _ := os.Getwd()
	milkyExePath, _ := filepath.Abs(filepath.Join(diceWorkdir, "milky", opts.BuiltInMode))
	configFilePath := filepath.Join(workDir, client.configFile)
	qrcodeFilePath := filepath.Join(workDir, "qrcode.png")
	milkyExePath = filepath.ToSlash(milkyExePath) // windows平台需要这个替换
	if runtime.GOOS == "windows" {
		milkyExePath += ".exe" //nolint:ineffassign
	}
	if mkdirErr := os.MkdirAll(workDir, 0o755); mkdirErr != nil {
		log.Errorf("创建 Milky 工作目录失败: %s", mkdirErr)
		return
	}
	_ = os.Chmod(milkyExePath, 0o755)
	// The temporary listener is released before the child binds, so another
	// process can still claim this port during the gap.
	port, err := GetRandomFreePort()
	if err != nil {
		log.Errorf("获取随机端口失败: %s", err)
		return
	}
	wsGateway := fmt.Sprintf("ws://127.0.0.1:%d/event", port)
	restGateway := fmt.Sprintf("http://127.0.0.1:%d/api", port)
	accessToken := pa.Token
	if accessToken == "" {
		accessToken = uuid.NewString()
	}
	config, err := opts.generateConfig(port, SealSignV3Url, accessToken, uin)
	if err != nil {
		log.Errorf("生成 Milky 配置文件失败: %s", err)
		return
	}
	// 从旧 Yogurt 切换时 config.json 可能已存在，WriteFile 不会收紧已有文件的权限。
	if opts.BuiltInMode == MilkyModeYogurtNeo {
		if err := os.Chmod(configFilePath, 0o600); err != nil && !os.IsNotExist(err) {
			log.Errorf("设置 Milky 配置文件权限失败: %s", err)
			return
		}
	}
	if err := os.WriteFile(configFilePath, config, 0o600); err != nil {
		log.Errorf("写入 Milky 配置文件失败: %s", err)
		return
	}
	pa.WsGateway = wsGateway
	pa.RestGateway = restGateway
	pa.Token = accessToken
	command := fmt.Sprintf(`"%s"`, milkyExePath)
	p := procs.NewProcess(command)
	p.Dir = workDir
	if opts.BuiltInMode != MilkyModeYogurtNeo {
		p.Env = []string{fmt.Sprintf("APP_LAUNCHER_SIG=%s", BuildSignature(uint64(uin)))}
	}
	chQrCode := make(chan int, 1)
	// Process output can arrive before Start returns. Callback-driven cleanup
	// must wait until the process is registered on the adapter.
	processRegistered := make(chan struct{})
	qrSignalCalled := atomic.Bool{}
	qrSignalCalled.Store(false)
	p.OutputHandler = func(line string, _type string) string {
		loginState, current := pa.milkyProcessLoginState(generation)
		if !current {
			return ""
		}
		// 登录中
		if loginState < MilkyLoginStateConnecting {
			// 读取二维码
			if strings.Contains(line, client.qrCode) && qrSignalCalled.CompareAndSwap(false, true) {
				chQrCode <- 1
			}

			// 登录成功
			if strings.Contains(line, client.online) {
				if !pa.setMilkyProcessLoginState(generation, MilkyLoginStateQRConnected) {
					return ""
				}
				log.Infof("Milky 登录成功，账号：<%s>(%s)", ep.Nickname, ep.UserID)
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)

				// 经测试，若不延时，登录成功的同一时刻进行ws正向连接有几率导致第一次连接失败
				time.Sleep(1 * time.Second)
				go doServe()
			}

			if strings.Contains(line, client.expired) ||
				(opts.BuiltInMode == MilkyModeYogurtNeo && strings.Contains(line, "二维码状态: EXPIRED")) {
				// 二维码过期，登录失败，杀掉进程
				if !pa.failMilkyProcessStart(generation) {
					return ""
				}
				log.Infof("Milky 二维码过期，登录失败，账号：%s", ep.UserID)
				d.MarkModified()
				d.Save(false)
				<-processRegistered
				// 仅停止产生过期通知的进程；旧回调不能清理后来启动的进程。
				// 由启动协程回收进程并保留 StateConnectionFailed。
				if err := p.Stop(); err != nil {
					log.Errorf("停止二维码过期的 Milky 进程失败: %v", err)
				}
			}
		}

		if opts.SignToken != "" {
			line = strings.ReplaceAll(line, opts.SignToken, "***")
		}
		if _type == "stderr" {
			log.Error("Milky Internal: ", strings.TrimSpace(line))
		} else {
			if ep.State != 1 {
				log.Info("Milky Internal: ", strings.TrimSpace(line))
			} else {
				log.Debug("Milky Internal: ", strings.TrimSpace(line))
			}
		}

		return ""
	}

	go func() {
		select {
		case <-chQrCode:
		case <-done:
			return
		}
		if !pa.isCurrentMilkyProcess(generation) {
			return
		}
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-done:
			return
		}
		if !pa.isCurrentMilkyProcess(generation) {
			return
		}
		if _, err := os.Stat(qrcodeFilePath); err == nil {
			log.Info("Milky 二维码已就绪")
			qrdata, err := os.ReadFile(qrcodeFilePath)
			if err == nil {
				if !pa.setMilkyProcessQRCode(generation, qrdata) {
					return
				}
				log.Info("Milky 读取二维码成功")
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)
			} else {
				if !pa.setMilkyProcessQRCode(generation, nil) {
					return
				}
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)
				log.Infof("Milky 读取二维码失败：%s", err)
			}
		}
	}()

	run := func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("MilkyInternal 异常: %v 堆栈: %v", r, string(debug.Stack()))
			}
		}()

		errRun := p.Start()
		if errRun != nil {
			log.Info("Milky 进程启动失败: ", errRun)
			if pa.failMilkyProcessStart(generation) {
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)
			}
			close(processRegistered)
			return
		}

		registered := pa.registerMilkyProcess(generation, p)
		close(processRegistered)
		if !registered {
			_ = p.Stop()
			_ = p.Wait()
			return
		}
		defer pa.finishMilkyProcess(generation, p)
		// processStartTime := time.Now().Unix()

		if d.Parent.progressExitGroupWin != 0 && p.Cmd != nil {
			errAdd := d.Parent.progressExitGroupWin.AddProcess(p.Cmd.Process)
			if errAdd != nil {
				log.Warn("添加到进程组失败，若主进程崩溃，Milky 进程可能需要手动结束")
			}
		}
		errRun = p.Wait() //nolint:ineffassign

		if errRun != nil {
			log.Info("Milky 进程异常退出: ", errRun)
		} else {
			log.Info("Milky 进程退出")
		}
	}

	runOwnsDone = true // 后续由 run 的 defer 在进程启动失败或退出时关闭 done。
	go run()
}

// GenerateMilkyConfig 生成内置协议端的配置，参数无效时返回 nil。
func GenerateMilkyConfig(port int, signServerUrl string, accessToken string, info *EndPointInfo) []byte {
	pa := info.Adapter.(*PlatformAdapterMilky)
	opts, err := NewBuiltinMilkyOptions(pa.BuiltInMode, pa.SignToken)
	if err != nil {
		return nil
	}
	uin, err := strconv.ParseInt(ExtractQQUserID(info.UserID), 10, 64)
	if err != nil {
		return nil
	}
	config, _ := opts.generateConfig(port, signServerUrl, accessToken, uin)
	return config
}

func (opts AddMilkyEcho) generateConfig(port int, signServerURL, accessToken string, uin int64) ([]byte, error) {
	switch opts.BuiltInMode {
	case "lagrangeV2":
		conf := strings.ReplaceAll(defaultLagrangeV2Config, "{WS端口}", strconv.Itoa(port))
		conf = strings.ReplaceAll(conf, "{NTSignServer地址}", signServerURL)
		conf = strings.ReplaceAll(conf, "{账号UIN}", strconv.FormatInt(uin, 10))
		conf = strings.ReplaceAll(conf, "{访问Token}", accessToken)
		return []byte(conf), nil
	case "yogurt", MilkyModeYogurtNeo:
		protocol := map[string]any{
			"uin":                  uin,
			"password":             "",
			"os":                   "Linux",
			"version":              "46494",
			"signApiUrl":           signServerURL,
			"pcLagrangeSignToken":  "placeholder",
			"androidUseLegacySign": false,
		}
		if opts.BuiltInMode == MilkyModeYogurtNeo {
			protocol["signApiUrl"] = "https://sealsignv4.sealdice.com/v2/sign"
			protocol["signApiHttpProxy"] = ""
			protocol["pcLagrangeSignToken"] = opts.SignToken
			protocol["pcSignProvider"] = "v2"
			protocol["autoRenewSession"] = true
		}
		return json.MarshalIndent(map[string]any{
			"configVersion": 3,
			"protocol":      protocol,
			"milky": map[string]any{
				"http": map[string]any{
					"host":        "127.0.0.1",
					"port":        port,
					"prefix":      "",
					"accessToken": accessToken,
					"corsOrigins": []string{},
				},
				"webhook":           map[string]any{"endpoints": []string{}},
				"reportSelfMessage": true,
				"preloadContacts":   false,
				"ffmpegPath":        "",
			},
			"logging":  map[string]any{"ansiLevel": "ANSI256", "coreLogLevel": "DEBUG"},
			"security": map[string]any{"skipOnLaunchListenAddressCheck": false},
			"debug":    map[string]any{"enableFaceDetailsApi": false},
		}, "", "    ")
	default:
		return nil, errors.New("不支持的内置 Milky 模式")
	}
}

func findKeystoreFiles(root string) ([]string, error) {
	var matches []string
	re := regexp.MustCompile(`^\d+\.keystore$`)

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() && re.MatchString(d.Name()) {
			matches = append(matches, path)
		}

		return nil
	})

	return matches, err
}

func MilkyRemoveSession(dice *Dice, conn *EndPointInfo) {
	workDir := filepath.Join(dice.BaseConfig.DataDir, conn.RelWorkDir)
	keyStores, err := findKeystoreFiles(workDir)
	if err != nil {
		dice.Logger.Errorf("查找 keystore 文件失败: %v", err)
	}
	for _, file := range keyStores {
		if _, err := os.Stat(file); err == nil {
			_ = os.Remove(file)
		}
	}
}
