package dice

import (
	"context"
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
	"go.uber.org/zap/zapcore"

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

var defaultYogurtConfig = `{
    "configVersion": 3,
    "protocol": {
        "uin": {账号UIN},
        "password": "",
        "os": "Linux",
        "version": "46494",
        "signApiUrl": "{NTSignServer地址}",
        "pcLagrangeSignToken": "placeholder",
        "androidUseLegacySign": false
    },
    "milky": {
        "http": {
            "host": "127.0.0.1",
            "port": {WS端口},
            "prefix": "",
            "accessToken": "{访问Token}",
            "corsOrigins": []
        },
        "webhook": {
            "endpoints": []
        },
        "reportSelfMessage": true,
        "preloadContacts": false,
        "ffmpegPath": ""
    },
    "logging": {
        "ansiLevel": "ANSI256",
        "coreLogLevel": "DEBUG"
    },
    "security": {
        "skipOnLaunchListenAddressCheck": false
    },
    "debug": {
        "enableFaceDetailsApi": false
    }
}`

var SealSignV3Url = ``

type AddMilkyEcho struct {
	Token       string
	WsGateway   string
	RestGateway string
	BuiltInMode string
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
	// 子进程 stderr 本身可能输出多行堆栈，转发时禁用 Go 侧自动堆栈，避免逐行叠加重复的 Go 栈帧。
	internalLog := log.Desugar().WithOptions(zap.AddStacktrace(zapcore.DPanicLevel)).Sugar()

	workDir := filepath.Join(d.BaseConfig.DataDir, ep.RelWorkDir)
	diceWorkdir, _ := os.Getwd()
	milkyExePath, _ := filepath.Abs(filepath.Join(diceWorkdir, fmt.Sprintf("milky/%s", pa.BuiltInMode)))
	var configFilePath string
	switch pa.BuiltInMode {
	case "lagrangeV2":
		configFilePath = filepath.Join(workDir, "appsettings.jsonc")
	case "yogurt":
		configFilePath = filepath.Join(workDir, "config.json")
	}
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
	config := GenerateMilkyConfig(port, SealSignV3Url, accessToken, ep)
	if len(config) == 0 {
		log.Errorf("不支持的内置 Milky 模式: %s", pa.BuiltInMode)
		return
	}
	if err := os.WriteFile(configFilePath, config, 0o644); err != nil {
		log.Errorf("写入 Milky 配置文件失败: %s", err)
		return
	}
	pa.WsGateway = wsGateway
	pa.RestGateway = restGateway
	pa.Token = accessToken
	command := fmt.Sprintf(`"%s"`, milkyExePath)
	p := procs.NewProcess(command)
	p.Dir = workDir
	p.Env = []string{
		fmt.Sprintf("APP_LAUNCHER_SIG=%s", BuildSignature(uint64(uin))),
	}
	chQrCode := make(chan int, 1)
	// Process output can arrive before Start returns. Callback-driven cleanup
	// must wait until the process is registered on the adapter.
	processRegistered := make(chan struct{})
	qrSignalCalled := atomic.Bool{}
	qrExpired := atomic.Bool{}
	p.OutputHandler = func(line string, _type string) string {
		if qrExpired.Load() {
			return ""
		}
		loginState, epState, current := pa.milkyProcessOutputState(generation)
		if !current || qrExpired.Load() {
			return ""
		}
		// 登录中
		if loginState < MilkyLoginStateConnecting {
			var qrcodeSignal string
			var onlineSignal string
			switch pa.BuiltInMode {
			case "lagrangeV2":
				qrcodeSignal = "Fetch QrCode Success"
				onlineSignal = "successfully logged in"
			case "yogurt":
				qrcodeSignal = "二维码文件已保存"
				onlineSignal = "已上线"
			}

			// 读取二维码
			if qrcodeSignal != "" && strings.Contains(line, qrcodeSignal) && !qrSignalCalled.Load() {
				qrSignalCalled.Store(true)
				chQrCode <- 1
			}

			// 登录成功
			if onlineSignal != "" && strings.Contains(line, onlineSignal) {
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

			if isMilkyQRCodeExpiredLine(pa.BuiltInMode, line) {
				if !qrExpired.CompareAndSwap(false, true) {
					return ""
				}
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
				if stopErr := p.Stop(); stopErr != nil && !errors.Is(stopErr, os.ErrProcessDone) {
					log.Errorf("停止二维码过期的 Milky 进程失败: %v", stopErr)
				}
				return ""
			}
		}

		if qrExpired.Load() {
			return ""
		}

		trimmed := strings.TrimSpace(line)
		if _type == "stderr" {
			if trimmed != "" {
				internalLog.Error("Milky Internal: ", trimmed)
			}
		} else {
			if epState != StateConnected {
				internalLog.Info("Milky Internal: ", trimmed)
			} else {
				internalLog.Debug("Milky Internal: ", trimmed)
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

		switch {
		case qrExpired.Load():
			log.Info("Milky 进程已停止（二维码过期）")
		case !pa.isCurrentMilkyProcess(generation):
			log.Info("Milky 进程已停止")
		case errRun != nil:
			log.Info("Milky 进程异常退出: ", errRun)
		default:
			log.Info("Milky 进程退出")
		}
	}

	runOwnsDone = true // 后续由 run 的 defer 在进程启动失败或退出时关闭 done。
	go run()
}

func isMilkyQRCodeExpiredLine(mode string, line string) bool {
	switch mode {
	case "lagrangeV2":
		return strings.Contains(line, "QrCode State: CodeExpired")
	case "yogurt":
		return strings.Contains(line, "二维码已过期") || strings.Contains(line, "CODE_EXPIRED")
	default:
		return false
	}
}

// GenerateMilkyConfig 似乎暂时不需要 APPInfo, 如果以后需要了再改成双返回值
func GenerateMilkyConfig(port int, signServerUrl string, accessToken string, info *EndPointInfo) []byte {
	pa := info.Adapter.(*PlatformAdapterMilky)
	switch pa.BuiltInMode {
	case "lagrangeV2":
		conf := strings.ReplaceAll(defaultLagrangeV2Config, "{WS端口}", strconv.Itoa(port))
		conf = strings.ReplaceAll(conf, "{NTSignServer地址}", signServerUrl)
		conf = strings.ReplaceAll(conf, "{账号UIN}", info.UserID[3:])
		conf = strings.ReplaceAll(conf, "{访问Token}", accessToken)
		return []byte(conf)
	case "yogurt":
		conf := strings.ReplaceAll(defaultYogurtConfig, "{WS端口}", strconv.Itoa(port))
		conf = strings.ReplaceAll(conf, "{NTSignServer地址}", signServerUrl)
		conf = strings.ReplaceAll(conf, "{账号UIN}", info.UserID[3:])
		conf = strings.ReplaceAll(conf, "{访问Token}", accessToken)
		return []byte(conf)
	default:
		return nil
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
