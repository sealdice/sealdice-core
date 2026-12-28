package dice

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	qqconstant "github.com/sealdice/botgo/constant"
	"github.com/sealdice/botgo/event"
	qqwebhook "github.com/sealdice/botgo/interaction/webhook"
	"github.com/skip2/go-qrcode"
	"github.com/tidwall/gjson"

	qqbot "github.com/sealdice/botgo"
	"github.com/sealdice/botgo/dto"
	"github.com/sealdice/botgo/dto/keyboard"
	qqapi "github.com/sealdice/botgo/openapi"
	qqtoken "github.com/sealdice/botgo/token"
	ds "github.com/sealdice/dicescript"
	"golang.org/x/oauth2"

	"sealdice-core/dice/events"
	"sealdice-core/message"
	"sealdice-core/utils"
)

// Official QQ 当前使用 qqbot-at-user 标签表示提及；解析端继续兼容旧的
// <@userID> 格式，以便平滑处理旧事件和已持久化消息。
var officialQQAtRegex = regexp.MustCompile(`(?:<qqbot-at-user\s+id="([^"]+)"\s*/>|<@!?(\S+?)>)`)

// 被动消息限制
const (
	officialQQPassiveMsgLimit = 5
	officialQQBatchPageSize   = 4
	// officialQQMessageTypeNudge 是官方 QQ 群聊戳一戳事件的 message_type。
	// botgo 内置的消息类型只定义了普通文本、ARK、引用等，戳一戳仍以消息事件下发。
	officialQQMessageTypeNudge = 104
	// officialQQAPITimeout 定义 OpenAPI 请求超时时间。富媒体通过 URL 上传时需等待服务端拉取完整文件，官方文档建议放宽超时。
	officialQQAPITimeout = 60 * time.Second
)

// officialQQMediaCodeRe 匹配富媒体 CQ 码(图片/语音/文件)，用于消息单元化。
var officialQQMediaCodeRe = regexp.MustCompile(`^\[CQ:(image|record|file)[,\]]`)

type officialQQMsgUnit struct {
	text  string
	media bool
}

func officialQQMentionTarget(match []string) string {
	if len(match) < 2 {
		return ""
	}
	for _, target := range match[1:] {
		if target != "" {
			return target
		}
	}
	return ""
}

func formatOfficialQQAtUser(target string) string {
	return fmt.Sprintf(`<qqbot-at-user id="%s" />`, target)
}

func renderOfficialQQGroupAtTarget(target string) string {
	if target == "all" {
		return ""
	}
	return formatOfficialQQAtUser(target)
}

func rewriteOfficialQQGroupAtTags(text string, normalizeTarget func(string) string) string {
	return officialQQAtRegex.ReplaceAllStringFunc(text, func(tag string) string {
		target := officialQQMentionTarget(officialQQAtRegex.FindStringSubmatch(tag))
		if target == "" {
			return tag
		}
		return renderOfficialQQGroupAtTarget(normalizeTarget(target))
	})
}

type PaginationItem struct {
	Pages      []string
	CreatedAt  time.Time
	BatchPages [][]string // 批量模式(富媒体4+1分页)：每页的消息单元文本
}

type PlatformAdapterOfficialQQ struct {
	EndPoint    *EndPointInfo `json:"-" yaml:"-"`
	DiceServing bool          `yaml:"-"`

	AppID       string `json:"appID"       yaml:"appID"`
	AppSecret   string `json:"-"           yaml:"appSecret"`
	Token       string `json:"-"           yaml:"token,omitempty"` // Deprecated: preserved for old configurations and never used.
	UIN         string `json:"uin"         yaml:"uin,omitempty"`
	OnlyQQGuild bool   `json:"onlyQQGuild" yaml:"onlyQQGuild"`

	// Webhook配置
	UseWebhook  bool   `json:"useWebhook"    yaml:"useWebhook"`  // 是否使用Webhook模式
	WebhookPath string `json:"webhookPath"   yaml:"webhookPath"` // Webhook路径，默认/webhook
	WebhookPort int    `json:"webhookPort"   yaml:"webhookPort"` // Webhook端口，默认8099

	Api            qqapi.OpenAPI        `json:"-" yaml:"-"`
	SessionManager qqbot.SessionManager `json:"-" yaml:"-"`
	Ctx            context.Context      `json:"-" yaml:"-"`
	CancelFunc     context.CancelFunc   `json:"-" yaml:"-"`
	tokenSource    oauth2.TokenSource   `json:"-" yaml:"-"`
	botID          string               `json:"-" yaml:"-"`

	// Webhook服务
	webhookServer  *http.Server          `json:"-" yaml:"-"`
	webhookDeduper *qqwebhook.TTLDeduper `json:"-" yaml:"-"`

	paginationCache map[string]*PaginationItem `json:"-" yaml:"-"`
	paginationMu    sync.Mutex                 `json:"-" yaml:"-"`

	// 扫码登录状态（参考 milky 的 BuiltInLoginState / QrCodeData 设计）
	// 当 AppID 为空时，Serve() 会进入扫码登录分支
	QrLoginState OfficialQQLoginState      `json:"qrLoginState" yaml:"-"`
	QrURL        string                    `json:"qrUrl"       yaml:"-"` // 当前二维码 URL
	QrCodeData   []byte                    `json:"-"           yaml:"-"` // 当前二维码图片数据（PNG），参考 milky 的 QrCodeData
	qrSession    *QQOfficialQrLoginSession `json:"-" yaml:"-"`
	qrMu         sync.Mutex                `json:"-" yaml:"-"`

	// 主动消息发送队列
	c2cSendQuota   *OfficialQQSendQuota `json:"-" yaml:"-"`
	groupSendQuota *OfficialQQSendQuota `json:"-" yaml:"-"`
	sendQuotaOnce  sync.Once            `json:"-" yaml:"-"`
}

type officialQQAdapterJSON struct {
	AppID               string               `json:"appID"`
	UIN                 string               `json:"uin"`
	AppSecretConfigured bool                 `json:"appSecretConfigured"`
	OnlyQQGuild         bool                 `json:"onlyQQGuild"`
	UseWebhook          bool                 `json:"useWebhook"`
	WebhookPath         string               `json:"webhookPath"`
	WebhookPort         int                  `json:"webhookPort"`
	QrLoginState        OfficialQQLoginState `json:"qrLoginState"`
}

func (pa *PlatformAdapterOfficialQQ) MarshalJSON() ([]byte, error) {
	pa.qrMu.Lock()
	qrLoginState := pa.QrLoginState
	pa.qrMu.Unlock()
	return json.Marshal(officialQQAdapterJSON{
		AppID:               pa.AppID,
		UIN:                 pa.UIN,
		AppSecretConfigured: strings.TrimSpace(pa.AppSecret) != "",
		OnlyQQGuild:         pa.OnlyQQGuild,
		UseWebhook:          pa.UseWebhook,
		WebhookPath:         pa.WebhookPath,
		WebhookPort:         pa.WebhookPort,
		QrLoginState:        qrLoginState,
	})
}

type OfficialQQAccountProbeResult struct {
	UIN      string
	BotID    string
	Nickname string
}

type officialQQBotInfoResponse struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	ShareURL string `json:"share_url"`
}

type officialQQTransport interface {
	Transport(ctx context.Context, method, url string, body interface{}) ([]byte, error)
}

func extractOfficialQQBotUIN(link string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return "", fmt.Errorf("解析机器人分享链接失败: %w", err)
	}
	uin := strings.TrimSpace(parsed.Query().Get("robot_uin"))
	if uin == "" {
		return "", errors.New("机器人分享链接中缺少 robot_uin")
	}
	value, err := strconv.ParseUint(uin, 10, 64)
	if err != nil || value == 0 {
		return "", fmt.Errorf("机器人 UIN 无效: %q", uin)
	}
	return uin, nil
}

func extractOfficialQQBotUINFromResponse(body []byte) (string, error) {
	var response struct {
		URL     string `json:"url"`
		URLLink string `json:"url_link"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("解析机器人分享链接响应失败: %w", err)
	}
	link := strings.TrimSpace(response.URLLink)
	if link == "" {
		link = strings.TrimSpace(response.URL) // Compatibility with SDKs that expose this field as url.
	}
	if link == "" {
		return "", errors.New("机器人分享链接响应中缺少 url_link")
	}
	return extractOfficialQQBotUIN(link)
}

func getOfficialQQBotUINFromGeneratedLink(ctx context.Context, api officialQQTransport) (string, error) {
	body, err := api.Transport(
		ctx,
		http.MethodPost,
		qqconstant.APIDomain+"/v2/generate_url_link",
		map[string]string{"callback_data": "sealdice"},
	)
	if err != nil {
		return "", fmt.Errorf("生成机器人分享链接失败: %w", err)
	}
	return extractOfficialQQBotUINFromResponse(body)
}

func parseOfficialQQBotInfo(body []byte) (*officialQQBotInfoResponse, error) {
	var response officialQQBotInfoResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("解析机器人信息失败: %w", err)
	}
	response.ID = strings.TrimSpace(response.ID)
	response.Username = strings.TrimSpace(response.Username)
	response.ShareURL = strings.TrimSpace(response.ShareURL)
	if response.ID == "" {
		return nil, errors.New("机器人信息响应中缺少 id")
	}
	return &response, nil
}

func getOfficialQQBotInfo(ctx context.Context, api officialQQTransport) (*OfficialQQAccountProbeResult, error) {
	body, err := api.Transport(ctx, http.MethodGet, qqconstant.APIDomain+"/users/@me", nil)
	if err != nil {
		return nil, fmt.Errorf("获取机器人信息失败: %w", err)
	}
	botInfo, err := parseOfficialQQBotInfo(body)
	if err != nil {
		return nil, err
	}

	var shareURLErr error
	if botInfo.ShareURL != "" {
		if uin, err := extractOfficialQQBotUIN(botInfo.ShareURL); err == nil {
			return &OfficialQQAccountProbeResult{UIN: uin, BotID: botInfo.ID, Nickname: botInfo.Username}, nil
		} else {
			shareURLErr = err
		}
	} else {
		shareURLErr = errors.New("机器人信息响应中缺少 share_url")
	}

	// Older deployments may not include share_url in /users/@me yet.
	uin, generatedLinkErr := getOfficialQQBotUINFromGeneratedLink(ctx, api)
	if generatedLinkErr != nil {
		return nil, fmt.Errorf("无法从机器人信息或生成的分享链接获取 UIN: %w; %w", shareURLErr, generatedLinkErr)
	}
	return &OfficialQQAccountProbeResult{UIN: uin, BotID: botInfo.ID, Nickname: botInfo.Username}, nil
}

func ProbeOfficialQQAccount(ctx context.Context, appID, appSecret string) (*OfficialQQAccountProbeResult, error) {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	if appID == "" {
		return nil, errors.New("AppID 不能为空")
	}
	if appSecret == "" {
		return nil, errors.New("AppSecret 不能为空")
	}
	qqbot.SetLogger(NewDummyLogger())

	tokenSource := qqtoken.NewQQBotTokenSource(&qqtoken.QQBotCredentials{
		AppID:     appID,
		AppSecret: appSecret,
	})
	if _, err := tokenSource.Token(); err != nil {
		return nil, fmt.Errorf("获取 Access Token 失败: %w", err)
	}
	api := qqbot.NewOpenAPI(appID, tokenSource).WithTimeout(5 * time.Second)
	botInfo, err := getOfficialQQBotInfo(ctx, api)
	if err != nil {
		return nil, err
	}
	ws, err := api.WS(ctx, nil, "")
	if err != nil {
		return nil, fmt.Errorf("获取 QQ 官方机器人网关接入点失败，请检查 IP 白名单: %w", err)
	}
	if ws == nil {
		return nil, errors.New("QQ 官方机器人未返回网关接入点，请检查 IP 白名单")
	}
	return botInfo, nil
}

// FindOfficialQQEndpointByUIN 按 UIN 查找已存在的官方 QQ 连接；excludeID 非空时排除自身
func FindOfficialQQEndpointByUIN(s *IMSession, uin, excludeID string) *EndPointInfo {
	if s == nil {
		return nil
	}
	userID := formatDiceIDOfficialQQ(strings.TrimSpace(uin))
	if userID == formatDiceIDOfficialQQ("") {
		return nil
	}
	for _, endpoint := range s.EndPoints {
		if endpoint == nil {
			continue
		}
		if endpoint.Platform == "QQ" && endpoint.ProtocolType == "official" && endpoint.UserID == userID && endpoint.ID != excludeID {
			return endpoint
		}
	}
	return nil
}

func replaceOfficialQQCredentials(existing *EndPointInfo, source *PlatformAdapterOfficialQQ, probe *OfficialQQAccountProbeResult) (*PlatformAdapterOfficialQQ, error) {
	if existing == nil || source == nil || probe == nil {
		return nil, errors.New("official qq replacement data is incomplete")
	}
	adapter, ok := existing.Adapter.(*PlatformAdapterOfficialQQ)
	if !ok {
		return nil, errors.New("official qq existing endpoint adapter is invalid")
	}

	existingUIN := strings.TrimSpace(adapter.UIN)
	if existingUIN == "" {
		existingUIN, _ = extractOfficialQQUINFromUserID(existing.UserID)
	}
	if existingUIN != "" && existingUIN != strings.TrimSpace(probe.UIN) {
		return nil, fmt.Errorf("official qq existing endpoint UIN mismatch: existing=%s scanned=%s", existingUIN, probe.UIN)
	}

	adapter.AppID = strings.TrimSpace(source.AppID)
	adapter.AppSecret = strings.TrimSpace(source.AppSecret)
	adapter.UIN = strings.TrimSpace(probe.UIN)
	adapter.botID = strings.TrimSpace(probe.BotID)
	existing.UserID = formatDiceIDOfficialQQ(adapter.UIN)
	existing.Nickname = probe.Nickname
	return adapter, nil
}

func (pa *PlatformAdapterOfficialQQ) applyProbeResult(probe *OfficialQQAccountProbeResult) {
	if probe == nil || pa.EndPoint == nil {
		return
	}
	pa.UIN = strings.TrimSpace(probe.UIN)
	pa.botID = strings.TrimSpace(probe.BotID)
	pa.EndPoint.UserID = formatDiceIDOfficialQQ(pa.UIN)
	pa.EndPoint.Nickname = probe.Nickname
}

func (pa *PlatformAdapterOfficialQQ) stopSessionContext() {
	if pa.CancelFunc != nil {
		pa.CancelFunc()
	}
	pa.Ctx = nil
	pa.CancelFunc = nil
}

func (pa *PlatformAdapterOfficialQQ) failConnect() int {
	ep := pa.EndPoint
	if ep != nil {
		ep.State = 3
	}
	if pa.CancelFunc != nil {
		pa.CancelFunc()
	}
	pa.Api = nil
	pa.SessionManager = nil
	pa.Ctx = nil
	pa.CancelFunc = nil
	// 仅扫码流程需要同步更新二维码状态，避免普通重连误标 Failed
	pa.qrMu.Lock()
	isQrFlow := pa.QrLoginState == OfficialQQLoginStateConnecting ||
		pa.QrLoginState == OfficialQQLoginStateQRWaitingForScan ||
		pa.QrLoginState == OfficialQQLoginStateQRScanned
	pa.qrMu.Unlock()
	if isQrFlow {
		pa.markQrLoginFailed()
	}
	return 1
}

func (pa *PlatformAdapterOfficialQQ) Serve() int {
	ep := pa.EndPoint
	log := pa.EndPoint.Session.Parent.Logger

	if pa.Ctx != nil {
		log.Info("official qq session already running, skip Serve")
		return 0
	}

	pa.AppID = strings.TrimSpace(pa.AppID)
	pa.AppSecret = strings.TrimSpace(pa.AppSecret)
	pa.UIN = strings.TrimSpace(pa.UIN)

	// AppID 为空时进入扫码登录：异步生成二维码并轮询，
	// 扫码成功后探测凭据、检查重复账号，再启动连接
	if pa.AppID == "" {
		ctx, cancel := context.WithCancel(context.Background())
		pa.Ctx, pa.CancelFunc = ctx, cancel
		ep.State = 2
		log.Info("official qq AppID 为空，进入扫码登录流程")
		pa.serveQrLogin("sealdice")
		return 0
	}

	return pa.connect(nil)
}

// connect 建立正式连接。probe 非空时复用探测结果，避免重复拉取机器人信息。
// 调用方需确保 AppID/AppSecret 已就绪。
func (pa *PlatformAdapterOfficialQQ) connect(probe *OfficialQQAccountProbeResult) int {
	ep := pa.EndPoint
	log := ep.Session.Parent.Logger
	d := ep.Session.Parent
	pa.AppID = strings.TrimSpace(pa.AppID)
	pa.AppSecret = strings.TrimSpace(pa.AppSecret)
	pa.UIN = strings.TrimSpace(pa.UIN)

	log.Debug("official qq server")
	qqbot.SetLogger(NewDummyLogger())

	// 初始化OAuth2 token source
	pa.tokenSource = qqtoken.NewQQBotTokenSource(&qqtoken.QQBotCredentials{
		AppID:     pa.AppID,
		AppSecret: pa.AppSecret,
	})

	ctx, cancel := context.WithCancel(context.Background())
	pa.Ctx, pa.CancelFunc = ctx, cancel

	// 启动 token 自动刷新
	if err := qqtoken.StartRefreshAccessToken(ctx, pa.tokenSource); err != nil {
		log.Error("official qq 启动 token 刷新失败: ", err)
		return pa.failConnect()
	}

	pa.Api = qqbot.NewOpenAPI(pa.AppID, pa.tokenSource).WithTimeout(officialQQAPITimeout)

	botInfo := probe
	if botInfo == nil {
		var err error
		botInfo, err = getOfficialQQBotInfo(ctx, pa.Api)
		if err != nil {
			log.Error("official qq 获取机器人信息失败: ", err)
			return pa.failConnect()
		}
	}

	uin := botInfo.UIN
	if pa.UIN != "" && pa.UIN != uin {
		log.Errorf("official qq UIN 校验失败: 配置为 %s，远端返回 %s", pa.UIN, uin)
		return pa.failConnect()
	}
	if err := ensureOfficialQQIdentity(d, pa, botInfo.BotID, uin); err != nil {
		var migrationErr *officialQQIdentityMigrationError
		if errors.As(err, &migrationErr) {
			log.Error("official qq 身份数据迁移失败，将继续启动并在下次连接时重试: ", err)
		} else {
			log.Error("official qq 身份初始化失败: ", err)
			return pa.failConnect()
		}
	}

	pa.botID = botInfo.BotID
	ep.Nickname = botInfo.Nickname

	// 身份校验和可选的数据迁移完成后再开始接收事件。
	event.RegisterHandlersByAppID(
		pa.AppID,
		pa.makeHandlers()...,
	)

	// 区分 Webhook 还是 WebSocket 模式
	if pa.UseWebhook {
		// 启动 webhook 服务
		if pa.WebhookPath == "" {
			pa.WebhookPath = "/webhook"
		}
		if pa.WebhookPort == 0 {
			pa.WebhookPort = 8099
		}

		mux := http.NewServeMux()
		mux.Handle(pa.WebhookPath, newOfficialQQWebhookHandler(pa, func(err error) {
			log.Errorf("official qq webhook 处理失败: %v", err)
		}))

		addr := fmt.Sprintf(":%d", pa.WebhookPort)
		pa.webhookServer = &http.Server{
			Addr:              addr,
			Handler:           mux,
			ReadHeaderTimeout: 3 * time.Second,
		}

		go func() {
			log.Infof("official qq webhook: 监听地址 %s%s", addr, pa.WebhookPath)
			if err := pa.webhookServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error("official qq webhook服务器启动失败: ", err)
				if pa.Ctx == ctx {
					ep.State = 3
					ep.Enable = false
				}
			}
		}()

		ep.State = 1
		ep.Enable = true
		pa.clearQrLoginState()
		d.LastUpdatedTime = time.Now().Unix()
		d.Save(false)
		log.Info("official qq webhook模式启动成功")
		return 0
	}

	pa.SessionManager = qqbot.NewSessionManager()
	ep.State = 2
	log.Debug("official qq connecting")
	ws, err := pa.Api.WS(ctx, nil, "")
	if err != nil || ws == nil {
		log.Error("official qq 获取 ws 接入点失败? ", err)
		log.Error("official qq 提示：请确认在机器人后台配置 IP 白名单，并检查 AppID/AppSecret 是否正确")
		return pa.failConnect()
	}
	if ws.Shards == 0 {
		ws.Shards = 1
	}
	if ws.Shards > ws.SessionStartLimit.Remaining {
		log.Errorf(
			"official qq session limited: shards=%d remaining=%d resetAfter=%d maxConcurrency=%d",
			ws.Shards, ws.SessionStartLimit.Remaining, ws.SessionStartLimit.ResetAfter, ws.SessionStartLimit.MaxConcurrency,
		)
		return pa.failConnect()
	}

	var intent dto.Intent
	// 文字子频道at消息
	intent |= dto.IntentGuildAtMessage
	// 频道私信
	intent |= dto.IntentDirectMessages
	// 互动事件
	intent |= dto.IntentInteraction

	if !pa.OnlyQQGuild {
		// 群聊@消息、单聊、好友关系事件
		intent |= dto.IntentGroupMessages
		// 群成员进退群事件
		intent |= dto.IntentGroupMembers
	}

	log.Info("official qq WebSocket 正在建立；QQ 官方可能约每小时要求一次连接续期，自动重连属于正常现象")

	go func() {
		currentCtx := ctx
		defer func() {
			isCurrent := pa.Ctx == currentCtx
			// 防止崩掉进程
			if r := recover(); r != nil {
				log.Error("official qq 启动失败: ", r)
				if isCurrent {
					ep.State = 3
					ep.Enable = false
				}
			}
			if isCurrent {
				pa.Ctx = nil
				pa.CancelFunc = nil
				pa.SessionManager = nil
			}
		}()
		if startErr := pa.SessionManager.Start(currentCtx, ws, pa.tokenSource, &intent); startErr != nil {
			log.Error("official qq session manager 启动失败: ", startErr)
			if pa.Ctx == currentCtx {
				ep.State = 3
				ep.Enable = false
			}
		}
	}()

	ep.State = 1
	ep.Enable = true
	pa.clearQrLoginState()
	d.LastUpdatedTime = time.Now().Unix()
	d.Save(false)
	log.Info("official qq 连接成功（WebSocket）；QQ 官方续期重连会自动恢复，不需要手动重启")
	return 0
}

// makeHandlers 构造事件处理器列表
func (pa *PlatformAdapterOfficialQQ) makeHandlers() []interface{} {
	handlers := []interface{}{
		// 频道@消息
		event.ATMessageEventHandler(pa.ChannelAtMessageReceive),
		// 频道私信
		event.DirectMessageEventHandler(pa.GuildDirectMessageReceive),
		// 互动事件 (按钮点击)
		event.InteractionEventHandler(pa.InteractionReceive),
	}

	if !pa.OnlyQQGuild {
		handlers = append(handlers,
			// 群聊@消息
			event.GroupATMessageEventHandler(pa.GroupAtMessageReceive),
			// 群聊普通消息(非@)
			event.GroupMessageEventHandler(pa.GroupMessageReceive),
			// 单聊消息
			event.C2CMessageEventHandler(pa.C2CMessageReceiveFromEvent),
			// 好友关系事件
			event.C2CFriendEventHandler(pa.C2CFriendReceive),
			// 机器人加入群聊
			event.GroupAddRobotEventHandler(pa.GroupAddRobotReceive),
			// 机器人退出群聊
			event.GroupDelRobotEventHandler(pa.GroupDelRobotReceive),
			// 群成员加群
			event.GroupMemberAddEventHandler(pa.GroupMemberAddReceive),
			// 群成员退群
			event.GroupMemberRemoveEventHandler(pa.GroupMemberRemoveReceive),
		)
	}

	return handlers
}

func (pa *PlatformAdapterOfficialQQ) InteractionReceive(eventRaw *dto.WSPayload, data *dto.WSInteractionData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到互动事件: %v, %v", eventRaw, data)

	qctx := context.Background()
	// 首先响应这个 interaction，让客户端停止loading
	if err := pa.Api.PutInteraction(qctx, data.ID, `{"code":0}`); err != nil {
		log.Errorf("official qq 响应互动事件失败: %v", err)
	}

	if data.Data == nil || data.Data.Type != dto.InteractionDataTypeInlineKeyboardClick {
		return nil
	}

	var resolved dto.Resolved
	if err := json.Unmarshal(data.Data.Resolved, &resolved); err != nil {
		log.Errorf("official qq 解析互动事件 Resolved 失败: %v", err)
		return nil
	}

	buttonData := resolved.ButtonData
	if !strings.HasPrefix(buttonData, "pg:") {
		return nil
	}

	// 格式 pg:<cacheID>:<pageIndex>
	parts := strings.Split(buttonData, ":")
	if len(parts) != 3 {
		return nil
	}

	cacheID := parts[1]
	pageIndexVal := parts[2]
	var pageIndex int
	if _, err := fmt.Sscanf(pageIndexVal, "%d", &pageIndex); err != nil {
		return err
	}

	pa.paginationMu.Lock()
	item, ok := pa.paginationCache[cacheID]
	pa.paginationMu.Unlock()

	if !ok {
		log.Warnf("official qq 翻页失败：未找到缓存的翻页消息ID %s", cacheID)
		return nil
	}

	if pageIndex < 0 || pageIndex >= len(item.Pages) {
		log.Warnf("official qq 翻页失败：页码 %d 越界 (总数 %d)", pageIndex, len(item.Pages))
		return nil
	}

	text := item.Pages[pageIndex]

	if len(item.BatchPages) == len(item.Pages) && len(item.BatchPages) > 0 {
		// 富媒体批量分页：每页包含多条消息单元，通过交互事件被动窗口逐条续发
		eventID := data.ID
		if eventRaw != nil && eventRaw.EventID != "" {
			eventID = eventRaw.EventID
		}

		eventCtx := pa.newEventMsgContext(eventID)
		keyboardObj := pa.buildPaginationKeyboard(cacheID, pageIndex, len(item.Pages))
		tail := pa.buildBatchTail(pageIndex, len(item.BatchPages), item.BatchPages)

		switch data.ChatType {
		case 0: // 频道
			pa.sendBatchPage(eventCtx, item.BatchPages[pageIndex], tail, keyboardObj, data.ChannelID, "", "", "group", "channel", "")
		case 1: // 群
			pa.sendBatchPage(eventCtx, item.BatchPages[pageIndex], tail, keyboardObj, "", data.GroupOpenID, formatDiceIDOfficialQQGroupOpenID(pa.UIN, data.GroupOpenID), "group", "group", "")
		case 2: // C2C
			pa.sendBatchPage(eventCtx, item.BatchPages[pageIndex], tail, keyboardObj, data.UserOpenID, "", "", "private", "c2c", "")
		default:
			switch data.Scene {
			case "group":
				pa.sendBatchPage(eventCtx, item.BatchPages[pageIndex], tail, keyboardObj, "", data.GroupOpenID, formatDiceIDOfficialQQGroupOpenID(pa.UIN, data.GroupOpenID), "group", "group", "")
			case "c2c":
				pa.sendBatchPage(eventCtx, item.BatchPages[pageIndex], tail, keyboardObj, data.UserOpenID, "", "", "private", "c2c", "")
			default:
				if data.ChannelID != "" {
					pa.sendBatchPage(eventCtx, item.BatchPages[pageIndex], tail, keyboardObj, data.ChannelID, "", "", "group", "channel", "")
				}
			}
		}
		return nil
	}

	toCreate := &dto.MessageToCreate{
		MsgSeq: rand.Uint32()%10000000 + 1,
	}

	if eventRaw != nil && eventRaw.EventID != "" {
		toCreate.EventID = eventRaw.EventID
	} else {
		toCreate.EventID = data.ID
	}

	keyboardObj := pa.buildPaginationKeyboard(cacheID, pageIndex, len(item.Pages))

	if pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown {
		toCreate.MsgType = 2
		toCreate.Markdown = &dto.Markdown{
			Content: text,
		}
		if keyboardObj != nil {
			toCreate.Keyboard = keyboardObj
		}
	} else {
		toCreate.MsgType = 0
		toCreate.Content = text
	}

	ctx := &MsgContext{
		EndPoint: pa.EndPoint,
		Session:  s,
		Dice:     s.Parent,
	}

	// 根据 chat_type 发送
	switch data.ChatType {
	case 0: // 频道
		msg, err := pa.Api.PostMessage(qctx, data.ChannelID, toCreate)
		if err != nil {
			log.Errorf("official qq 翻页发送频道消息失败：%v", err)
		} else if msg != nil {
			ctx.MessageType = "group"
			pa.EndPoint.Session.OnMessageSend(ctx, &Message{
				Platform:    "QQ",
				MessageType: "group",
				Message:     text,
				GroupID:     data.ChannelID,
				Sender: SenderBase{
					UserID:   pa.EndPoint.UserID,
					Nickname: pa.EndPoint.Nickname,
				},
				RawID: msg.ID,
			}, "")
		}
	case 1: // 群
		msg, err := pa.Api.PostGroupMessage(qctx, data.GroupOpenID, toCreate)
		if err != nil {
			log.Errorf("official qq 翻页发送群聊消息失败：%v", err)
		} else if msg != nil {
			ctx.MessageType = "group"
			groupID := formatDiceIDOfficialQQGroupOpenID(pa.UIN, data.GroupOpenID)
			pa.EndPoint.Session.OnMessageSend(ctx, &Message{
				Platform:    "QQ",
				MessageType: "group",
				Message:     text,
				GroupID:     groupID,
				Sender: SenderBase{
					UserID:   pa.EndPoint.UserID,
					Nickname: pa.EndPoint.Nickname,
				},
				RawID: msg.ID,
			}, "")
		}
	case 2: // C2C
		msg, err := pa.Api.PostC2CMessage(qctx, data.UserOpenID, toCreate)
		if err != nil {
			log.Errorf("official qq 翻页发送私聊消息失败： %v", err)
		} else if msg != nil {
			ctx.MessageType = "private"
			pa.EndPoint.Session.OnMessageSend(ctx, &Message{
				Platform:    "QQ",
				MessageType: "private",
				Message:     text,
				Sender: SenderBase{
					UserID:   pa.EndPoint.UserID,
					Nickname: pa.EndPoint.Nickname,
				},
				RawID: msg.ID,
			}, "")
		}
	default:
		switch data.Scene {
		case "group":
			msg, err := pa.Api.PostGroupMessage(qctx, data.GroupOpenID, toCreate)
			if err != nil {
				log.Errorf("official qq 翻页发送群聊消息失败： %v", err)
			} else if msg != nil {
				ctx.MessageType = "group"
				groupID := formatDiceIDOfficialQQGroupOpenID(pa.UIN, data.GroupOpenID)
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "group",
					Message:     text,
					GroupID:     groupID,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, "")
			}
		case "c2c":
			msg, err := pa.Api.PostC2CMessage(qctx, data.UserOpenID, toCreate)
			if err != nil {
				log.Errorf("official qq 翻页发送私聊消息失败：%v", err)
			} else if msg != nil {
				ctx.MessageType = "private"
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "private",
					Message:     text,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, "")
			}
		default:
			if data.ChannelID != "" {
				msg, err := pa.Api.PostMessage(qctx, data.ChannelID, toCreate)
				if err != nil {
					log.Errorf("official qq 翻页发送频道消息失败： %v", err)
				} else if msg != nil {
					ctx.MessageType = "group"
					pa.EndPoint.Session.OnMessageSend(ctx, &Message{
						Platform:    "QQ",
						MessageType: "group",
						Message:     text,
						GroupID:     data.ChannelID,
						Sender: SenderBase{
							UserID:   pa.EndPoint.UserID,
							Nickname: pa.EndPoint.Nickname,
						},
						RawID: msg.ID,
					}, "")
				}
			}
		}
	}

	return nil
}

// newEventMsgContext 构造携带交互事件 EventID 的上下文
// 使后续被动消息通过 EventID 进入新的被动回复窗口。
func (pa *PlatformAdapterOfficialQQ) newEventMsgContext(eventID string) *MsgContext {
	ctx := &MsgContext{
		EndPoint: pa.EndPoint,
		Session:  pa.EndPoint.Session,
		Dice:     pa.EndPoint.Session.Parent,
	}
	ctx.vm = ds.NewVM()
	ctx.vm.Attrs.Store("$tEventID", ds.NewStrVal(eventID))
	return ctx
}

// sendBatchPage 发送富媒体批量分页的一页：逐条发送内容消息
// 再视情况以尾部纯文本消息承载“继续查看”按钮(占被动窗口第 5 条)。

func (pa *PlatformAdapterOfficialQQ) sendBatchPage(ctx *MsgContext, page []string, tail string, keyboardObj *keyboard.MessageKeyboard, receiverID, groupID, targetGroupID, msgType, kind, nameCardLine string) {
	recordCtx := &MsgContext{
		EndPoint:               pa.EndPoint,
		Session:                pa.EndPoint.Session,
		Dice:                   pa.EndPoint.Session.Parent,
		officialQQNameCardLine: nameCardLine,
	}
	record := func(msg *dto.Message, text string) {
		recordCtx.MessageType = msgType
		pa.EndPoint.Session.OnMessageSend(recordCtx, &Message{
			Platform:    "QQ",
			MessageType: msgType,
			Message:     text,
			GroupID:     targetGroupID,
			Sender: SenderBase{
				UserID:   pa.EndPoint.UserID,
				Nickname: pa.EndPoint.Nickname,
			},
			RawID: msg.ID,
		}, "")
	}

	send := func(text string, kb *keyboard.MessageKeyboard) {
		var msg *dto.Message
		var err error
		switch kind {
		case "c2c":
			msg, err = pa.sendC2CMsgRaw(ctx, "", receiverID, text, kb)
		case "group":
			msg, err = pa.sendQQGroupMsgRaw(ctx, "", groupID, text, kb)
		case "channel":
			msg, err = pa.sendQQChannelMsgRaw(ctx, "", receiverID, text, kb)
		case "guildDM":
			if ctx == nil || ctx.Group == nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：无有效的上下文信息")
				return
			}
			channelID, guildID, _ := pa.mustExtractTwoID(ctx.Group.ChannelID)
			rowID, ok := VarGetValueStr(ctx, "$tMsgID")
			if !ok {
				rowID, ok = VarGetValueStr(ctx, "$tEventID")
			}
			if !ok || ctx.MessageType == "group" {
				g, c, err2 := pa.createQQGuildDirectChannel(ctx, guildID, receiverID)
				if err2 != nil {
					pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：", err2.Error())
					return
				}
				guildID = g
				channelID = c
			}
			msg, err = pa.sendQQGuildDirectMsgRaw(ctx, rowID, guildID, channelID, text, kb)
		default:
			pa.EndPoint.Session.Parent.Logger.Errorf("official qq 批量发送失败：未知的通道类型 %s", kind)
			return
		}
		if err != nil {
			pa.EndPoint.Session.Parent.Logger.Errorf("official qq 批量发送失败：%v", err)
		} else if msg != nil {
			record(msg, text)
		}
	}

	for _, unitText := range page {
		send(unitText, nil)
	}
	if tail != "" {
		send(tail, keyboardObj)
	}
}

// officialQQSplitTextList 将分块后的文本进一步拆分为消息单元，
// 并标记是否包含富媒体(图片/语音)。
func officialQQSplitTextList(textList []string) ([]officialQQMsgUnit, bool) {
	var units []officialQQMsgUnit
	hasMedia := false
	for _, chunk := range textList {
		for _, u := range officialQQSplitUnits(chunk) {
			if u.media {
				hasMedia = true
			}
			units = append(units, u)
		}
	}
	return units, hasMedia
}

// packAndCacheBatchPages 将消息单元按 4+1 打包为分页并写入翻页缓存，
// 返回第一页内容、尾部提示文本和继续按钮键盘。
func (pa *PlatformAdapterOfficialQQ) packAndCacheBatchPages(units []officialQQMsgUnit, nameCardLine string) ([]string, string, *keyboard.MessageKeyboard) {
	pages := officialQQPackUnits(units, officialQQBatchPageSize)
	cacheID := generateCacheID()
	batchPages := make([][]string, len(pages))
	for i, pg := range pages {
		batchPages[i] = make([]string, len(pg))
		for j, u := range pg {
			batchPages[i][j] = u.text
		}
	}
	cachePages := batchPages
	if nameCardLine != "" {
		cachePages = make([][]string, len(batchPages))
		for i := range batchPages {
			cachePages[i] = append([]string(nil), batchPages[i]...)
		}
		if len(cachePages[0]) > 0 {
			cachePages[0][0] = stripOfficialQQNameCard(nameCardLine, cachePages[0][0])
		}
	}
	pa.addToBatchPaginationCache(cacheID, cachePages)
	return batchPages[0], pa.buildBatchTail(0, len(batchPages), batchPages), pa.buildPaginationKeyboard(cacheID, 0, len(batchPages))
}

// sendBatchFirstPage 统一发送批量分页的第一页，
// 根据 idType 分发到 C2C/频道私信/群聊/频道。
func (pa *PlatformAdapterOfficialQQ) sendBatchFirstPage(ctx *MsgContext, activeCtx *MsgContext, uid string, idType int, receiverID, groupID string, batchPages []string, tail string, keyboardObj *keyboard.MessageKeyboard) {
	nameCardLine := officialQQNameCardLineOf(ctx)
	switch idType {
	case OpenQQUserOpenid:
		pa.sendBatchPage(activeCtx, batchPages, tail, keyboardObj, receiverID, "", "", "private", "c2c", nameCardLine)
	case OpenQQCHUser:
		pa.sendBatchPage(ctx, batchPages, tail, keyboardObj, receiverID, "", "", "private", "guildDM", nameCardLine)
	case OpenQQGroupOpenid:
		pa.sendBatchPage(activeCtx, batchPages, tail, keyboardObj, "", groupID, uid, "group", "group", nameCardLine)
	case OpenQQCHChannel:
		pa.sendBatchPage(activeCtx, batchPages, tail, keyboardObj, receiverID, "", uid, "group", "channel", nameCardLine)
	default:
		if uid != "" {
			pa.EndPoint.Session.Parent.Logger.Errorf("official qq 发送消息失败：错误的id[%s]类型-%d", uid, idType)
		}
	}
}

func (pa *PlatformAdapterOfficialQQ) ChannelAtMessageReceive(event *dto.WSPayload, data *dto.WSATMessageData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到文字频道消息：%v, %v", event, data)

	s.Execute(pa.EndPoint, pa.channelMsgToStdMsg(data), false)
	return nil
}

func (pa *PlatformAdapterOfficialQQ) channelMsgToStdMsg(msgQQ *dto.WSATMessageData) *Message {
	msg := new(Message)
	timestamp, _ := msgQQ.Timestamp.Time()
	msg.Time = timestamp.Unix()
	msg.MessageType = "group"
	msg.Message = msgQQ.Content
	msg.RawID = msgQQ.ID
	msg.Platform = "OpenQQCH"
	msg.GuildID = formatDiceIDOfficialQQChGuild(msgQQ.GuildID)
	channelID := formatDiceIDOfficialQQChannel(msgQQ.GuildID, msgQQ.ChannelID)
	msg.GroupID = channelID
	msg.ChannelID = channelID
	if msgQQ.Author != nil {
		msg.Sender.Nickname = msgQQ.Author.Username
		msg.Sender.UserID = formatDiceIDOfficialQQCh(msgQQ.Author.ID)
	}
	return msg
}

func (pa *PlatformAdapterOfficialQQ) GuildDirectMessageReceive(event *dto.WSPayload, data *dto.WSDirectMessageData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到频道私信消息：%v, %v", event, data)

	s.Execute(pa.EndPoint, pa.guildDirectMsgToStdMsg(data), false)
	return nil
}

func (pa *PlatformAdapterOfficialQQ) guildDirectMsgToStdMsg(msgQQ *dto.WSDirectMessageData) *Message {
	msg := new(Message)
	timestamp, _ := msgQQ.Timestamp.Time()
	msg.Time = timestamp.Unix()
	msg.MessageType = "private"
	msg.Message = msgQQ.Content
	msg.RawID = msgQQ.ID
	msg.Platform = "OpenQQCH"
	// 频道私信需要私信频道的 guild_id 和channel_id
	channelID := formatDiceIDOfficialQQChannel(msgQQ.GuildID, msgQQ.ChannelID)
	msg.GroupID = channelID
	msg.ChannelID = channelID
	if msgQQ.Author != nil {
		msg.Sender.Nickname = msgQQ.Author.Username
		msg.Sender.UserID = formatDiceIDOfficialQQCh(msgQQ.Author.ID)
	}
	return msg
}

func (pa *PlatformAdapterOfficialQQ) GroupAtMessageReceive(event *dto.WSPayload, data *dto.WSGroupATMessageData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到群聊消息：%v, %v", event, data)

	msg := pa.groupMsgToStdMsg(event, data)
	pa.receiveOfficialLogFW(event, msg)
	s.Execute(pa.EndPoint, msg, false)
	return nil
}

func (pa *PlatformAdapterOfficialQQ) groupMsgToStdMsg(event *dto.WSPayload, msgQQ *dto.WSGroupATMessageData) *Message {
	msg := new(Message)
	timestamp, _ := msgQQ.Timestamp.Time()
	msg.Time = timestamp.Unix()
	msg.MessageType = "group"
	msg.Message = msgQQ.Content
	msg.RawID = msgQQ.ID
	msg.Platform = "OpenQQ"
	msg.GroupID = formatDiceIDOfficialQQGroupOpenID(pa.UIN, msgQQ.GroupOpenID)
	if msgQQ.Author != nil {
		if msgQQ.Author.Username != "" {
			msg.Sender.Nickname = msgQQ.Author.Username
		} else if len(msgQQ.Author.MemberOpenID) >= 4 {
			msg.Sender.Nickname = "用户" + msgQQ.Author.MemberOpenID[len(msgQQ.Author.MemberOpenID)-4:]
		} else {
			msg.Sender.Nickname = "用户"
		}
		msg.Sender.UserID = formatDiceIDOfficialQQMemberOpenID(pa.UIN, msgQQ.GroupOpenID, msgQQ.Author.MemberOpenID)
		msg.Sender.GroupRole = msgQQ.Author.MemberRole
	}
	pa.populateGroupMentionedInfo(msg, msgQQ.Mentions)

	botSelfOpenID := pa.parseBotSelfOpenID(event)

	if botSelfOpenID == "" {
		botSelfOpenID = pa.botID
	}

	m := officialQQAtRegex.FindStringSubmatch(msgQQ.Content)
	if target := officialQQMentionTarget(m); target != "" {
		msg.TmpUID = officialQQUserIDPrefix + target
	} else if botSelfOpenID != "" {
		msg.TmpUID = "OpenQQ:" + botSelfOpenID
	}

	appendAttachmentsToMessage(msg, msgQQ.Attachments)

	return msg
}

// GroupMessageReceive 处理群聊普通消息
func (pa *PlatformAdapterOfficialQQ) GroupMessageReceive(event *dto.WSPayload, data *dto.WSGroupMessageData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	if data != nil && data.MessageType == officialQQMessageTypeNudge {
		log.Debugf("official qq: 收到群聊戳一戳事件: %s", data.ID)
		pa.handleGroupNudge(event, data)
		return nil
	}
	log.Debugf("official qq: 收到群聊普通消息：%v, %v", event, data)

	msg := pa.groupNormalMsgToStdMsg(event, data)
	pa.receiveOfficialLogFW(event, msg)
	s.Execute(pa.EndPoint, msg, false)
	return nil
}

type officialQQNudgeUser struct {
	ID             string `json:"id"`
	Username       string `json:"username"`
	UserOpenID     string `json:"user_openid"`
	UnionOpenID    string `json:"union_openid"`
	MemberOpenID   string `json:"member_openid"`
	MemberNickname string `json:"member_nickname"`
	IsYou          bool   `json:"is_you"`
}

type officialQQGroupNudge struct {
	From *officialQQNudgeUser `json:"from"`
	To   *officialQQNudgeUser `json:"to"`
}

type officialQQC2CNudge struct {
	From   *officialQQNudgeUser `json:"from"`
	To     *officialQQNudgeUser `json:"to"`
	Action string               `json:"action"`
}

func parseOfficialQQNudge[T any](event *dto.WSPayload) *T {
	if event == nil || len(event.RawMessage) == 0 {
		return nil
	}
	type nudgeData struct {
		Nudge *T `json:"nudge"`
	}
	type nudgeEnvelope struct {
		Data nudgeData `json:"data"`
		D    nudgeData `json:"d"`
	}
	var envelope nudgeEnvelope
	if err := json.Unmarshal(event.RawMessage, &envelope); err != nil {
		return nil
	}
	if envelope.Data.Nudge != nil {
		return envelope.Data.Nudge
	}
	return envelope.D.Nudge
}

func parseOfficialQQGroupNudge(event *dto.WSPayload) *officialQQGroupNudge {
	return parseOfficialQQNudge[officialQQGroupNudge](event)
}

func parseOfficialQQC2CNudge(event *dto.WSPayload) *officialQQC2CNudge {
	return parseOfficialQQNudge[officialQQC2CNudge](event)
}

// buildOfficialQQGroupPoke 将官方戳一戳载荷转换为海豹的 PokeEvent。
// 只有其他用户戳机器人时才返回事件；机器人戳别人或用户戳别人的回执不参与触发。
func (pa *PlatformAdapterOfficialQQ) buildOfficialQQGroupPoke(data *dto.WSGroupMessageData, nudge *officialQQGroupNudge) (*Message, *events.PokeEvent) {
	if data == nil || nudge == nil || nudge.From == nil || nudge.To == nil {
		return nil, nil
	}
	if nudge.From.IsYou || !nudge.To.IsYou {
		return nil, nil
	}
	groupOpenID := strings.TrimSpace(data.GroupOpenID)
	senderOpenID := strings.TrimSpace(nudge.From.MemberOpenID)
	if senderOpenID == "" {
		senderOpenID = strings.TrimSpace(nudge.From.ID)
	}
	if groupOpenID == "" || senderOpenID == "" {
		return nil, nil
	}

	groupID := formatDiceIDOfficialQQGroupOpenID(pa.UIN, groupOpenID)
	senderID := formatDiceIDOfficialQQMemberOpenID(pa.UIN, groupOpenID, senderOpenID)
	targetID := pa.EndPoint.UserID
	if targetID == "" {
		targetID = formatDiceIDOfficialQQ(pa.UIN)
	}
	if senderID == targetID {
		return nil, nil
	}

	nickname := strings.TrimSpace(nudge.From.MemberNickname)
	if nickname == "" {
		nickname = strings.TrimSpace(nudge.From.Username)
	}
	if nickname == "" {
		if len(senderOpenID) >= 4 {
			nickname = "用户" + senderOpenID[len(senderOpenID)-4:]
		} else {
			nickname = "用户"
		}
	}

	msg := &Message{
		Time:        time.Now().Unix(),
		MessageType: "group",
		RawID:       data.ID,
		Platform:    "OpenQQ",
		GroupID:     groupID,
		Sender: SenderBase{
			UserID:   senderID,
			Nickname: nickname,
		},
	}
	poke := &events.PokeEvent{
		GroupID:  groupID,
		SenderID: senderID,
		TargetID: targetID,
	}
	return msg, poke
}

// handleGroupNudge 分发官方 QQ 群戳一戳事件。
// 在有序 intake 中同步处理，确保完成后再确认事件，并保持到达顺序。
func (pa *PlatformAdapterOfficialQQ) handleGroupNudge(event *dto.WSPayload, data *dto.WSGroupMessageData) {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	nudge := parseOfficialQQGroupNudge(event)
	msg, poke := pa.buildOfficialQQGroupPoke(data, nudge)
	if msg == nil || poke == nil {
		log.Debugf("official qq: 忽略不完整的群戳一戳事件: %s", data.ID)
		return
	}
	ctx := CreateTempCtx(pa.EndPoint, msg)
	if ctx == nil {
		log.Warnf("official qq: 群戳一戳事件无法创建消息上下文: %s", data.ID)
		return
	}
	if data.ID != "" {
		VarSetValueStr(ctx, "$tMsgID", data.ID)
	}
	pa.dispatchOfficialQQPoke(ctx, poke)
}

// dispatchOfficialQQPoke 同步分发已经构造好的官方 QQ 戳一戳事件。
func (pa *PlatformAdapterOfficialQQ) dispatchOfficialQQPoke(ctx *MsgContext, poke *events.PokeEvent) {
	defer ErrorLogAndContinue(pa.EndPoint.Session.Parent)
	pa.EndPoint.Session.OnPoke(ctx, poke)
}

func officialQQNudgeOpenID(user *officialQQNudgeUser) string {
	if user == nil {
		return ""
	}
	if openID := strings.TrimSpace(user.UserOpenID); openID != "" {
		return openID
	}
	return strings.TrimSpace(user.ID)
}

// buildOfficialQQC2CPoke 将官方 QQ 单聊戳一戳载荷转换为海豹的 PokeEvent。
// 单聊 nudge 没有群聊的 is_you 标记，因此按单聊发送者身份过滤机器人自身触发的回执。
func (pa *PlatformAdapterOfficialQQ) buildOfficialQQC2CPoke(data *dto.WSC2CMessageData, nudge *officialQQC2CNudge) (*Message, *events.PokeEvent) {
	if data == nil || nudge == nil || nudge.From == nil || nudge.To == nil {
		return nil, nil
	}
	senderOpenID := officialQQNudgeOpenID(nudge.From)
	targetOpenID := officialQQNudgeOpenID(nudge.To)
	if senderOpenID == "" || targetOpenID == "" || senderOpenID == targetOpenID {
		return nil, nil
	}
	if botOpenID := strings.TrimSpace(pa.botID); botOpenID != "" && senderOpenID == botOpenID {
		return nil, nil
	}

	senderID := formatDiceIDOfficialQQUserOpenID(pa.UIN, senderOpenID)
	targetID := pa.EndPoint.UserID
	if targetID == "" {
		targetID = formatDiceIDOfficialQQ(pa.UIN)
	}
	nickname := strings.TrimSpace(nudge.From.Username)
	if nickname == "" {
		if len(senderOpenID) >= 4 {
			nickname = "用户" + senderOpenID[len(senderOpenID)-4:]
		} else {
			nickname = "用户"
		}
	}

	msg := &Message{
		Time:        time.Now().Unix(),
		MessageType: "private",
		RawID:       data.ID,
		Platform:    "OpenQQ",
		Sender: SenderBase{
			UserID:   senderID,
			Nickname: nickname,
		},
	}
	poke := &events.PokeEvent{
		SenderID:  senderID,
		TargetID:  targetID,
		IsPrivate: true,
	}
	return msg, poke
}

// handleC2CNudge 分发官方 QQ 单聊戳一戳事件，与群聊一样等待处理完成后再返回。
func (pa *PlatformAdapterOfficialQQ) handleC2CNudge(event *dto.WSPayload, data *dto.WSC2CMessageData) {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	nudge := parseOfficialQQC2CNudge(event)
	msg, poke := pa.buildOfficialQQC2CPoke(data, nudge)
	if msg == nil || poke == nil {
		log.Debugf("official qq: 忽略不完整的单聊戳一戳事件: %s", data.ID)
		return
	}
	ctx := CreateTempCtx(pa.EndPoint, msg)
	if ctx == nil {
		log.Warnf("official qq: 单聊戳一戳事件无法创建消息上下文: %s", data.ID)
		return
	}
	if data.ID != "" {
		VarSetValueStr(ctx, "$tMsgID", data.ID)
	}
	ctx.IsPrivate = true
	pa.dispatchOfficialQQPoke(ctx, poke)
}

// groupNormalMsgToStdMsg 将群聊普通消息转换为标准消息
func (pa *PlatformAdapterOfficialQQ) groupNormalMsgToStdMsg(event *dto.WSPayload, msgQQ *dto.WSGroupMessageData) *Message {
	msg := new(Message)
	timestamp, _ := msgQQ.Timestamp.Time()
	msg.Time = timestamp.Unix()
	msg.MessageType = "group"
	msg.Message = msgQQ.Content
	msg.RawID = msgQQ.ID
	msg.Platform = "OpenQQ"
	msg.GroupID = formatDiceIDOfficialQQGroupOpenID(pa.UIN, msgQQ.GroupOpenID)
	if msgQQ.Author != nil {
		if msgQQ.Author.Username != "" {
			msg.Sender.Nickname = msgQQ.Author.Username
		} else if len(msgQQ.Author.MemberOpenID) >= 4 {
			msg.Sender.Nickname = "用户" + msgQQ.Author.MemberOpenID[len(msgQQ.Author.MemberOpenID)-4:]
		} else {
			msg.Sender.Nickname = "用户"
		}
		msg.Sender.UserID = formatDiceIDOfficialQQMemberOpenID(pa.UIN, msgQQ.GroupOpenID, msgQQ.Author.MemberOpenID)
		msg.Sender.GroupRole = msgQQ.Author.MemberRole
	}
	pa.populateGroupMentionedInfo(msg, msgQQ.Mentions)

	botSelfOpenID := pa.parseBotSelfOpenID(event)

	if botSelfOpenID == "" {
		botSelfOpenID = pa.botID
	}

	for _, match := range officialQQAtRegex.FindAllStringSubmatch(msgQQ.Content, -1) {
		if target := officialQQMentionTarget(match); target == botSelfOpenID {
			msg.TmpUID = officialQQUserIDPrefix + target
			break
		}
	}

	appendAttachmentsToMessage(msg, msgQQ.Attachments)

	return msg
}

// C2CMessageReceiveFromEvent 处理单聊消息（使用botgo dto 内置类型）
func (pa *PlatformAdapterOfficialQQ) C2CMessageReceiveFromEvent(payload *dto.WSPayload, data *dto.WSC2CMessageData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	if data != nil && data.MessageType == officialQQMessageTypeNudge {
		log.Debugf("official qq: 收到单聊戳一戳事件: %s", data.ID)
		pa.handleC2CNudge(payload, data)
		return nil
	}
	log.Debugf("official qq: 收到单聊消息: %v", data)

	msg := pa.c2cMsgToStdMsg(data)
	pa.receiveOfficialLogFW(payload, msg)
	s.Execute(pa.EndPoint, msg, false)
	return nil
}

// c2cMsgToStdMsg 将单聊消息转换为标准消息
func (pa *PlatformAdapterOfficialQQ) c2cMsgToStdMsg(msgQQ *dto.WSC2CMessageData) *Message {
	msg := new(Message)
	timestamp, _ := msgQQ.Timestamp.Time()
	msg.Time = timestamp.Unix()
	msg.MessageType = "private"
	msg.Message = msgQQ.Content
	msg.RawID = msgQQ.ID
	msg.Platform = "OpenQQ"
	if msgQQ.Author != nil {
		userOpenID := msgQQ.Author.UserOpenID
		if msgQQ.Author.Username != "" {
			msg.Sender.Nickname = msgQQ.Author.Username
		} else if len(userOpenID) >= 4 {
			msg.Sender.Nickname = "用户" + userOpenID[len(userOpenID)-4:]
		} else {
			msg.Sender.Nickname = "用户"
		}
		msg.Sender.UserID = formatDiceIDOfficialQQUserOpenID(pa.UIN, userOpenID)
	}
	appendAttachmentsToMessage(msg, msgQQ.Attachments)
	return msg
}

// GroupMemberAddReceive 处理群成员增加事件
func (pa *PlatformAdapterOfficialQQ) GroupMemberAddReceive(event *dto.WSPayload, data *dto.WSGroupMemberAddData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到群成员增加事件：%v, %v", event, data)

	groupID := formatDiceIDOfficialQQGroupOpenID(pa.UIN, data.GroupOpenID)
	userID := formatDiceIDOfficialQQMemberOpenID(pa.UIN, data.GroupOpenID, data.MemberOpenID)

	// 如果是机器人自己加入群聊
	if userID == pa.EndPoint.UserID || data.MemberOpenID == "" || data.MemberOpenID == "BOT" {
		ctx := &MsgContext{EndPoint: pa.EndPoint, Session: s, Dice: s.Parent}
		ctx.Group = SetBotOnAtGroup(ctx, groupID)
		ctx.Group.DiceIDExistsMap.Store(ctx.EndPoint.UserID, true)
		ctx.Group.EnteredTime = time.Now().Unix()
		ctx.Group.MarkDirty(ctx.Dice)

		if event != nil && event.EventID != "" {
			VarSetValueStr(ctx, "$tEventID", event.EventID)
		}

		log.Infof("official qq: 机器人加入群 %s", groupID)

		// 发送入群致辞
		go func() {
			time.Sleep(2 * time.Second)
			ctx.Player = &GroupPlayerInfo{}
			text := DiceFormatTmpl(ctx, "核心:骰子进群")
			for _, i := range ctx.SplitText(text) {
				pa.SendToGroup(ctx, groupID, strings.TrimSpace(i), "")
			}
		}()
	} else {
		// 普通成员进群
		ctx := &MsgContext{EndPoint: pa.EndPoint, Session: s, Dice: s.Parent}
		if event != nil && event.EventID != "" {
			VarSetValueStr(ctx, "$tEventID", event.EventID)
		}

		msg := &Message{
			Time:        data.Timestamp,
			MessageType: "group",
			Platform:    "QQ",
			GroupID:     groupID,
			Sender: SenderBase{
				UserID:   userID,
				Nickname: "用户",
			},
		}
		if len(data.MemberOpenID) >= 4 {
			msg.Sender.Nickname = "用户" + data.MemberOpenID[len(data.MemberOpenID)-4:]
		}

		pa.EndPoint.Session.OnGroupMemberJoined(ctx, msg)
	}

	return nil
}

// GroupMemberRemoveReceive 处理群成员减少事件
func (pa *PlatformAdapterOfficialQQ) GroupMemberRemoveReceive(event *dto.WSPayload, data *dto.WSGroupMemberRemoveData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到群成员减少事件：%v, %v", event, data)

	groupID := formatDiceIDOfficialQQGroupOpenID(pa.UIN, data.GroupOpenID)
	userID := formatDiceIDOfficialQQMemberOpenID(pa.UIN, data.GroupOpenID, data.MemberOpenID)

	// 如果是机器人自己被移出群
	if userID == pa.EndPoint.UserID || data.MemberOpenID == "" || data.MemberOpenID == "BOT" {
		groupName := s.Parent.Parent.TryGetGroupName(groupID)

		txt := fmt.Sprintf("official qq: 离开群组: <%s>(%s)", groupName, groupID)
		log.Info(txt)

		group, exists := s.ServiceAtNew.Load(groupID)
		if exists {
			group.DiceIDExistsMap.Delete(pa.EndPoint.UserID)
			group.MarkDirty(s.Parent)
		}
	}

	return nil
}

// GroupAddRobotReceive 处理机器人加入群聊事件
func (pa *PlatformAdapterOfficialQQ) GroupAddRobotReceive(event *dto.WSPayload, data *dto.WSGroupRobotEventData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到机器人加入群聊事件：%v, %v", event, data)

	// 转化为WSGroupMemberAddData
	memberData := &dto.WSGroupMemberAddData{
		GroupOpenID:    data.GroupOpenID,
		MemberOpenID:   "BOT",
		OpMemberOpenID: data.OpMemberOpenID,
		Timestamp:      data.Timestamp,
	}
	return pa.GroupMemberAddReceive(event, memberData)
}

// GroupDelRobotReceive 处理机器人退出群聊事件
func (pa *PlatformAdapterOfficialQQ) GroupDelRobotReceive(event *dto.WSPayload, data *dto.WSGroupRobotEventData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到机器人退出群聊事件：%v, %v", event, data)

	// 转化为WSGroupMemberRemoveData
	memberData := &dto.WSGroupMemberRemoveData{
		GroupOpenID:    data.GroupOpenID,
		MemberOpenID:   "BOT",
		OpMemberOpenID: data.OpMemberOpenID,
		Timestamp:      data.Timestamp,
	}
	return pa.GroupMemberRemoveReceive(event, memberData)
}

// C2CFriendReceive 处理好友关系变动事件
func (pa *PlatformAdapterOfficialQQ) C2CFriendReceive(event *dto.WSPayload, data *dto.WSC2CFriendData) error {
	s := pa.EndPoint.Session
	log := s.Parent.Logger
	log.Debugf("official qq: 收到好友事件: %s, %v, %v", event.Type, event, data)

	switch event.Type {
	case dto.EventC2CFriendAdd:
		userID := formatDiceIDOfficialQQUserOpenID(pa.UIN, data.OpenID)

		ctx := &MsgContext{EndPoint: pa.EndPoint, Session: s, Dice: s.Parent}
		if event != nil && event.EventID != "" {
			VarSetValueStr(ctx, "$tEventID", event.EventID)
		}

		msg := &Message{
			Time:        int64(data.Timestamp),
			MessageType: "private",
			Platform:    "QQ",
			Message:     "",
			Sender: SenderBase{
				UserID:   userID,
				Nickname: "用户",
			},
		}
		if len(data.OpenID) >= 4 {
			msg.Sender.Nickname = "用户" + data.OpenID[len(data.OpenID)-4:]
		}

		ctx.Group, ctx.Player = GetPlayerInfoBySender(ctx, msg)
		welcomeStr := DiceFormatTmpl(ctx, "核心:骰子成为好友")
		log.Infof("official qq: 与%s 成为好友，发送好友致辞 %s", userID, welcomeStr)

		go func() {
			time.Sleep(2 * time.Second)
			for _, i := range ctx.SplitText(welcomeStr) {
				pa.SendToPerson(ctx, userID, strings.TrimSpace(i), "")
			}
			if groupInfo, ok := ctx.Session.ServiceAtNew.Load(msg.GroupID); ok {
				groupInfo.TriggerExtHook(ctx.Dice, func(ext *ExtInfo) func() {
					if ext.OnBecomeFriend == nil {
						return nil
					}
					return func() { ext.OnBecomeFriend(ctx, msg) }
				})
			}
		}()
	case dto.EventC2CFriendDel:
		userID := formatDiceIDOfficialQQUserOpenID(pa.UIN, data.OpenID)
		log.Infof("official qq: 与 %s 解除好友关系", userID)
	default:
		// 忽略其他事件
	}

	return nil
}
func (pa *PlatformAdapterOfficialQQ) initPaginationCache() {
	pa.paginationMu.Lock()
	defer pa.paginationMu.Unlock()
	if pa.paginationCache == nil {
		pa.paginationCache = make(map[string]*PaginationItem)
	}
}

func (pa *PlatformAdapterOfficialQQ) addToPaginationCache(id string, pages []string) {
	pa.initPaginationCache()
	pa.paginationMu.Lock()
	defer pa.paginationMu.Unlock()

	now := time.Now()
	if len(pa.paginationCache) > 1000 {
		for k, v := range pa.paginationCache {
			if now.Sub(v.CreatedAt) > 1*time.Hour || len(pa.paginationCache) > 1000 {
				delete(pa.paginationCache, k)
			}
		}
	}

	pa.paginationCache[id] = &PaginationItem{
		Pages:     pages,
		CreatedAt: now,
	}
}

func (pa *PlatformAdapterOfficialQQ) addToBatchPaginationCache(id string, batchPages [][]string) {
	pageTexts := make([]string, len(batchPages))
	for i, units := range batchPages {
		pageTexts[i] = strings.Join(units, "")
	}
	pa.addToPaginationCache(id, pageTexts)
	pa.paginationMu.Lock()
	defer pa.paginationMu.Unlock()
	item := pa.paginationCache[id]
	if item == nil {
		return
	}
	item.BatchPages = batchPages
}

func generateCacheID() string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 6)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))]
	}
	return string(b)
}

// officialQQSplitUnits 将一段文本拆分为消息单元。
func officialQQSplitUnits(chunk string) []officialQQMsgUnit {
	normalized := message.ImageRewrite(chunk, message.SealCodeToCqCode)
	var units []officialQQMsgUnit
	cur := officialQQMsgUnit{}
	flush := func() {
		if cur.text != "" {
			units = append(units, cur)
			cur = officialQQMsgUnit{}
		}
	}

	pos := 0
	for pos < len(normalized) {
		idx := strings.Index(normalized[pos:], "[CQ:")
		if idx < 0 {
			cur.text += normalized[pos:]
			break
		}
		idx += pos
		cur.text += normalized[pos:idx]

		end := strings.Index(normalized[idx:], "]")
		if end < 0 {
			cur.text += normalized[idx:]
			break
		}
		end += idx + 1

		code := normalized[idx:end]
		if officialQQMediaCodeRe.MatchString(code) {
			if cur.media {
				flush()
			}
			cur.media = true
		}
		cur.text += code
		pos = end
	}
	flush()
	return units
}

// officialQQPackUnits 将消息单元打包为"页"：每页最多 size 个单元(即 size 条内容消息)。
func officialQQPackUnits(units []officialQQMsgUnit, size int) [][]officialQQMsgUnit {
	var pages [][]officialQQMsgUnit
	for i := 0; i < len(units); i += size {
		end := i + size
		if end > len(units) {
			end = len(units)
		}
		pages = append(pages, units[i:end])
	}
	return pages
}

func (pa *PlatformAdapterOfficialQQ) buildPaginationKeyboard(cacheID string, pageIndex int, totalPages int) *keyboard.MessageKeyboard {
	if totalPages <= 1 || pageIndex >= totalPages-1 {
		return nil
	}
	return &keyboard.MessageKeyboard{
		Content: &keyboard.CustomKeyboard{
			Rows: []*keyboard.Row{
				{
					Buttons: []*keyboard.Button{
						{
							ID: fmt.Sprintf("next_%s_%d", cacheID, pageIndex+1),
							RenderData: &keyboard.RenderData{
								Label:        fmt.Sprintf("下一页(%d/%d)", pageIndex+1, totalPages),
								VisitedLabel: "跳转中……",
								Style:        1, // 蓝色线框
							},
							Action: &keyboard.Action{
								Type: keyboard.ActionTypeCallback, // Callback
								Data: fmt.Sprintf("pg:%s:%d", cacheID, pageIndex+1),
								Permission: &keyboard.Permission{
									Type: keyboard.PermissionTypAll, // 所有人可操作
								},
							},
						},
					},
				},
			},
		},
	}
}

// buildBatchTail 生成批量发送某一页的尾部提示文本。
func (pa *PlatformAdapterOfficialQQ) buildBatchTail(pageIndex, totalPages int, batchPages [][]string) string {
	if pageIndex >= totalPages-1 {
		return ""
	}
	totalUnits := 0
	for _, page := range batchPages {
		totalUnits += len(page)
	}
	shown := 0
	for _, page := range batchPages[:pageIndex] {
		shown += len(page)
	}
	shown += len(batchPages[pageIndex])
	remaining := totalUnits - shown
	if remaining <= 0 {
		return ""
	}
	return fmt.Sprintf("已展示 %d/%d 条，还有 %d 条。", shown, totalUnits, remaining)
}

func (pa *PlatformAdapterOfficialQQ) shutdownWebhookServer() {
	if pa.webhookServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := pa.webhookServer.Shutdown(ctx); err != nil {
			pa.EndPoint.Session.Parent.Logger.Warn("official qq webhook server graceful shutdown failed, forcing close: ", err)
			_ = pa.webhookServer.Close()
		}
		cancel()
		pa.webhookServer = nil
	}
	if pa.webhookDeduper != nil {
		pa.webhookDeduper.Stop()
		pa.webhookDeduper = nil
	}
}

func (pa *PlatformAdapterOfficialQQ) DoRelogin() bool {
	if pa.CancelFunc != nil {
		pa.CancelFunc()
	}
	pa.EndPoint.Session.Parent.Logger.Infof("正在启用 official qq 服务")
	pa.EndPoint.State = 0
	pa.EndPoint.Enable = false
	pa.Api = nil
	pa.Ctx = nil
	pa.CancelFunc = nil
	pa.tokenSource = nil
	pa.clearQrLoginState()
	pa.shutdownWebhookServer()
	return pa.Serve() == 0
}

func (pa *PlatformAdapterOfficialQQ) SetEnable(enable bool) {
	d := pa.EndPoint.Session.Parent
	ep := pa.EndPoint
	if enable {
		if pa.Ctx == nil {
			ep.Enable = false
			pa.DiceServing = false
			ep.State = 2
			ServerOfficialQQ(d, ep)
		} else {
			ep.Enable = true
			ep.State = 1
		}
	} else {
		ep.State = 0
		ep.Enable = false
		if pa.CancelFunc != nil {
			pa.CancelFunc()
		}
		pa.shutdownWebhookServer()
		pa.CancelFunc = nil
		pa.Ctx = nil
		pa.tokenSource = nil
		pa.clearQrLoginState()
	}
	d.LastUpdatedTime = time.Now().Unix()
}

func (pa *PlatformAdapterOfficialQQ) SendSegmentToGroup(ctx *MsgContext, groupID string, msg []message.IMessageElement, flag string) {
}

func (pa *PlatformAdapterOfficialQQ) SendSegmentToPerson(ctx *MsgContext, userID string, msg []message.IMessageElement, flag string) {
}

func (pa *PlatformAdapterOfficialQQ) SendToPerson(ctx *MsgContext, uid string, text string, flag string) {
	userID, idType := pa.mustExtractID(uid)

	maxLen := 900
	totalLen := len(text)
	if totalLen > 900*5 {
		maxLen = totalLen/5 + 50
		if maxLen > 2800 {
			maxLen = 2800
		}
	}
	textList := utils.SplitLongText(text, maxLen, utils.DefaultSplitPaginationHint)
	if !pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown {
		if len(textList) > officialQQPassiveMsgLimit {
			textList = textList[:officialQQPassiveMsgLimit]
		}
	}

	// 将文本块进一步拆分为消息单元，并统计是否包含富媒体
	units, hasMedia := officialQQSplitTextList(textList)

	var activeCtx *MsgContext = nil
	var activeRowID = ""
	if ctx != nil && ctx.MessageType == "private" && ctx.Player != nil && ctx.Player.UserID == uid {
		activeRowID, _ = VarGetValueStr(ctx, "$tMsgID")
		if activeRowID == "" {
			activeRowID, _ = VarGetValueStr(ctx, "$tEventID")
		}
		if activeRowID != "" {
			activeCtx = ctx
		}
	}

	if pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown && len(textList) > 1 && !hasMedia {
		cacheID := generateCacheID()
		pa.addToPaginationCache(cacheID, stripOfficialQQNameCardFromPages(officialQQNameCardLineOf(ctx), textList))

		keyboardObj := pa.buildPaginationKeyboard(cacheID, 0, len(textList))

		if idType == OpenQQUserOpenid {
			msg, err := pa.sendC2CMsgRaw(activeCtx, activeRowID, userID, textList[0], keyboardObj)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "private",
					Message:     textList[0],
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
			return
		}

		if idType != OpenQQCHUser {
			// pa.EndPoint.Session.Parent.Logger.Error("official qq 发送私聊消息失败：不支持该功能")
			return
		}

		if ctx == nil || ctx.Group == nil {
			pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：无有效的上下文信息")
			return
		}

		channelID, guildID, _ := pa.mustExtractTwoID(ctx.Group.ChannelID)
		rowID, ok := VarGetValueStr(ctx, "$tMsgID")
		if !ok {
			rowID, ok = VarGetValueStr(ctx, "$tEventID")
		}
		if !ok || ctx.MessageType == "group" {
			g, c, err := pa.createQQGuildDirectChannel(ctx, guildID, userID)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：", err.Error())
				return
			}
			guildID = g
			channelID = c
		}
		msg, err := pa.sendQQGuildDirectMsgRaw(ctx, rowID, guildID, channelID, textList[0], keyboardObj)
		if err == nil && msg != nil {
			pa.EndPoint.Session.OnMessageSend(ctx, &Message{
				Platform:    "QQ",
				MessageType: "private",
				Message:     textList[0],
				Sender: SenderBase{
					UserID:   pa.EndPoint.UserID,
					Nickname: pa.EndPoint.Nickname,
				},
				RawID: msg.ID,
			}, flag)
		}
		return
	}

	if pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown && len(units) > officialQQPassiveMsgLimit {
		firstPage, tail, keyboardObj := pa.packAndCacheBatchPages(units, officialQQNameCardLineOf(ctx))
		pa.sendBatchFirstPage(ctx, activeCtx, uid, idType, userID, "", firstPage, tail, keyboardObj)
		return
	}

	if !pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown {
		for _, t := range textList {
			if idType == OpenQQUserOpenid {
				msg, err := pa.sendC2CMsgRaw(activeCtx, activeRowID, userID, t, nil)
				if err == nil && msg != nil {
					pa.EndPoint.Session.OnMessageSend(ctx, &Message{
						Platform:    "QQ",
						MessageType: "private",
						Message:     t,
						Sender: SenderBase{
							UserID:   pa.EndPoint.UserID,
							Nickname: pa.EndPoint.Nickname,
						},
						RawID: msg.ID,
					}, flag)
				}
				continue
			}

			if idType != OpenQQCHUser {
				// pa.EndPoint.Session.Parent.Logger.Error("official qq 发送私聊消息失败：不支持该功能")
				return
			}

			if ctx == nil || ctx.Group == nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：无有效的上下文信息")
				return
			}

			channelID, guildID, _ := pa.mustExtractTwoID(ctx.Group.ChannelID)
			rowID, ok := VarGetValueStr(ctx, "$tMsgID")
			if !ok {
				rowID, ok = VarGetValueStr(ctx, "$tEventID")
			}
			if !ok || ctx.MessageType == "group" {
				// 需要主动发起私信
				g, c, err := pa.createQQGuildDirectChannel(ctx, guildID, userID)
				if err != nil {
					pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：", err.Error())
					return
				}
				guildID = g
				channelID = c
			}
			msg, err := pa.sendQQGuildDirectMsgRaw(ctx, rowID, guildID, channelID, t, nil)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "private",
					Message:     t,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
		}
		return
	}

	for _, u := range units {
		if idType == OpenQQUserOpenid {
			msg, err := pa.sendC2CMsgRaw(activeCtx, activeRowID, userID, u.text, nil)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "private",
					Message:     u.text,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
			continue
		}

		if idType != OpenQQCHUser {
			// pa.EndPoint.Session.Parent.Logger.Error("official qq 发送私聊消息失败：不支持该功能")
			return
		}

		if ctx == nil || ctx.Group == nil {
			pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：无有效的上下文信息")
			return
		}

		channelID, guildID, _ := pa.mustExtractTwoID(ctx.Group.ChannelID)
		rowID, ok := VarGetValueStr(ctx, "$tMsgID")
		if !ok {
			rowID, ok = VarGetValueStr(ctx, "$tEventID")
		}
		if !ok || ctx.MessageType == "group" {
			// 需要主动发起私信
			g, c, err := pa.createQQGuildDirectChannel(ctx, guildID, userID)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：", err.Error())
				return
			}
			guildID = g
			channelID = c
		}
		msg, err := pa.sendQQGuildDirectMsgRaw(ctx, rowID, guildID, channelID, u.text, nil)
		if err == nil && msg != nil {
			pa.EndPoint.Session.OnMessageSend(ctx, &Message{
				Platform:    "QQ",
				MessageType: "private",
				Message:     u.text,
				Sender: SenderBase{
					UserID:   pa.EndPoint.UserID,
					Nickname: pa.EndPoint.Nickname,
				},
				RawID: msg.ID,
			}, flag)
		}
	}
}

func (pa *PlatformAdapterOfficialQQ) createQQGuildDirectChannel( /* ctx */ _ *MsgContext, guildID, userID string) (string, string, error) {
	if guildID == "" || userID == "" {
		err := errors.New("创建私信频道的参数不全")
		pa.EndPoint.Session.Parent.Logger.Error("official qq 创建私信频道失败：" + err.Error())
		return "", "", err
	}
	qctx := context.Background()
	toCreate := &dto.DirectMessageToCreate{
		SourceGuildID: guildID,
		RecipientID:   userID,
	}
	info, err := pa.Api.CreateDirectMessage(qctx, toCreate)
	if err != nil {
		pa.EndPoint.Session.Parent.Logger.Error("official qq 创建私信频道失败：" + err.Error())
		return "", "", err
	}
	return info.GuildID, info.ChannelID, nil
}

func (pa *PlatformAdapterOfficialQQ) initMessageToCreate(ctx *MsgContext, rowMsgID string) *dto.MessageToCreate {
	toCreate := &dto.MessageToCreate{
		MsgSeq: rand.Uint32()%10000000 + 1,
	}
	if ctx != nil {
		if eventID, ok := VarGetValueStr(ctx, "$tEventID"); ok && eventID != "" {
			toCreate.EventID = eventID
		} else {
			toCreate.MsgID = rowMsgID
		}
	} else {
		toCreate.MsgID = rowMsgID
	}
	return toCreate
}

func (pa *PlatformAdapterOfficialQQ) finalizeMessageToCreate(toCreate *dto.MessageToCreate, content string, keyboardObj *keyboard.MessageKeyboard, isFinal bool) {
	if toCreate.Media == nil && content == "" && toCreate.MessageReference == nil {
		return
	}

	useMarkdown := pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown
	if useMarkdown && toCreate.MsgType != 7 {
		toCreate.MsgType = 2
		toCreate.Markdown = &dto.Markdown{
			Content: content,
		}
		if isFinal && keyboardObj != nil {
			toCreate.Keyboard = keyboardObj
		}
	} else {
		toCreate.Content = content
		if toCreate.MsgType != 7 {
			toCreate.MsgType = 0
		}
		if isFinal && keyboardObj != nil {
			toCreate.Keyboard = keyboardObj
		}
	}
}

func (pa *PlatformAdapterOfficialQQ) prepareMediaMessage(file *message.FileElement) (string, []byte, error) {
	url := file.URL
	if pa.EndPoint.Session.Parent.Config.OfficialQQFileSendBase64 || isLocalOrNonPublic(url) {
		data, err := getElementBytes(file)
		if err != nil {
			return "", nil, err
		}
		return url, data, nil
	}
	return url, nil, nil
}

func (pa *PlatformAdapterOfficialQQ) sendQQGuildDirectMsgRaw(ctx *MsgContext, rowMsgID string, guildID, channelID string, text string, keyboardObj *keyboard.MessageKeyboard) (*dto.Message, error) {
	qctx := context.Background()
	elems := message.ConvertStringMessage(text)
	var (
		content string
		msgRef  *dto.MessageReference
	)

	for _, elem := range elems {
		switch e := elem.(type) {
		case *message.TextElement:
			content += e.Content
		case *message.ImageElement:
		case *message.ReplyElement:
			msgRef = &dto.MessageReference{
				MessageID:             e.ReplySeq,
				IgnoreGetMessageError: true,
			}
		}
	}

	dMsg := &dto.DirectMessage{
		GuildID:   guildID,
		ChannelID: channelID,
	}
	toCreate := pa.initMessageToCreate(ctx, rowMsgID)
	toCreate.MessageReference = msgRef
	pa.finalizeMessageToCreate(toCreate, content, keyboardObj, true)

	res, err := pa.Api.PostDirectMessage(qctx, dMsg, toCreate)
	if err != nil {
		pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道私信消息失败：", err.Error())
	}
	return res, err
}

func (pa *PlatformAdapterOfficialQQ) uploadC2CMedia(qctx context.Context, userOpenID string, file *message.FileElement, fileType int) (*dto.MediaInfo, error) {
	url, data, err := pa.prepareMediaMessage(file)
	if err != nil {
		return nil, err
	}
	sendURL := url
	if data != nil {
		sendURL = ""
	}
	fMsg := &C2CRichMediaMessage{
		FileType:   fileType,
		URL:        sendURL,
		FileData:   data,
		SrvSendMsg: false,
	}
	media, err := pa.Api.PostC2CMessage(qctx, userOpenID, fMsg)
	if err != nil {
		return nil, err
	}
	return &dto.MediaInfo{
		FileInfo: media.FileInfo,
	}, nil
}

func (pa *PlatformAdapterOfficialQQ) uploadGroupMedia(qctx context.Context, groupID string, file *message.FileElement, fileType int) (*dto.MediaInfo, error) {
	url, data, err := pa.prepareMediaMessage(file)
	if err != nil {
		return nil, err
	}
	sendURL := url
	if data != nil {
		sendURL = ""
	}
	fMsg := &dto.MessageMediaToCreate{
		FileType:   fileType,
		URL:        sendURL,
		FileData:   data,
		SrvSendMsg: false,
	}
	media, err := pa.Api.PostGroupFile(qctx, groupID, fMsg)
	if err != nil {
		return nil, err
	}
	decodedFileInfo, decodeErr := base64.StdEncoding.DecodeString(media.FileInfo)
	if decodeErr != nil {
		decodedFileInfo = []byte(media.FileInfo)
	}
	return &dto.MediaInfo{
		FileInfo: decodedFileInfo,
	}, nil
}

// sendC2CMsgRaw 发送单聊消息（使用msg_id被动回复）
func (pa *PlatformAdapterOfficialQQ) sendC2CMsgRaw(ctx *MsgContext, rowMsgID, userOpenID string, text string, keyboardObj *keyboard.MessageKeyboard) (*dto.Message, error) {
	qctx := context.Background()
	elems := message.ConvertStringMessage(text)
	var (
		content string
		msgRef  *dto.MessageReference
	)

	toCreate := pa.initMessageToCreate(ctx, rowMsgID)

	var lastRes *dto.Message
	var lastErr error

	sendCurrent := func(isFinal bool) {
		pa.finalizeMessageToCreate(toCreate, content, keyboardObj, isFinal)
		if toCreate.Media == nil && toCreate.Content == "" && toCreate.Markdown == nil && toCreate.MessageReference == nil {
			return
		}
		// 主动消息（无 msg_id/event_id）需要排队限流
		if toCreate.MsgID == "" && toCreate.EventID == "" {
			if err := pa.waitC2CActiveQuota(qctx, userOpenID); err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送单聊消息失败：" + err.Error())
				lastErr = err
				return
			}
		}
		res, err := pa.Api.PostC2CMessage(qctx, userOpenID, toCreate)
		if err != nil {
			pa.EndPoint.Session.Parent.Logger.Error("official qq 发送单聊消息失败：" + err.Error())
			lastErr = err
		} else {
			lastRes = res
		}
	}

	for _, elem := range elems {
		switch e := elem.(type) {
		case *message.TextElement:
			content += textLinkStrip(e.Content)
		case *message.ReplyElement:
			msgRef = &dto.MessageReference{
				MessageID:             e.ReplySeq,
				IgnoreGetMessageError: true,
			}
			toCreate.MessageReference = msgRef
		case *message.ImageElement:
			media, err := pa.uploadC2CMedia(qctx, userOpenID, e.File, 1)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送单聊消息时，准备图片信息失败：" + err.Error())
				continue
			}

			if toCreate.Media != nil {
				sendCurrent(false)
				content = ""
				toCreate = pa.initMessageToCreate(ctx, rowMsgID)
				toCreate.MessageReference = msgRef
			}

			toCreate.MsgType = 7
			toCreate.Media = media
		case *message.RecordElement:
			media, err := pa.uploadC2CMedia(qctx, userOpenID, e.File, 3)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送单聊消息时，准备语音信息失败：" + err.Error())
				continue
			}

			if toCreate.Media != nil {
				sendCurrent(false)
				content = ""
				toCreate = pa.initMessageToCreate(ctx, rowMsgID)
				toCreate.MessageReference = msgRef
			}

			toCreate.MsgType = 7
			toCreate.Media = media
		case *message.FileElement:
			media, err := pa.uploadC2CMedia(qctx, userOpenID, e, 4)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送单聊消息时，准备文件信息失败：" + err.Error())
				continue
			}

			if toCreate.Media != nil {
				sendCurrent(false)
				content = ""
				toCreate = pa.initMessageToCreate(ctx, rowMsgID)
				toCreate.MessageReference = msgRef
			}

			toCreate.MsgType = 7
			toCreate.Media = media
		}
	}

	sendCurrent(true)
	return lastRes, lastErr
}

// 官方QQ主动消息频率限制：
// 超出频率时消息进入排队，按预约顺序依次发出；
const (
	officialQQC2CBotLimit      = 10 // 单聊：10次/秒
	officialQQC2CBotPeriod     = time.Second
	officialQQGroupBotLimit    = 60 // 群聊：60次/分钟
	officialQQGroupBotPeriod   = time.Minute
	officialQQRelationLimit    = 20 // 单个用户/群：20次/分钟
	officialQQRelationPeriod   = time.Minute
	officialQQDailyLimit       = 1000            // 每日上限：1000条/用户或群
	officialQQMaxQueueDelay    = 5 * time.Minute // 最大排队等待时长
	officialQQRelationMapLimit = 2048            // 清理阈值
)

// OfficialQQSendQuota 主动消息发送队列。
type OfficialQQSendQuota struct {
	mu sync.Mutex

	botLimit  int
	botPeriod time.Duration
	botStamps []time.Time

	relStamps map[string][]time.Time

	dailyDay   string
	dailyCount map[string]int
}

var officialQQTimeZone = time.FixedZone("CST", 8*3600)

// reserve 为 targetID 的一次主动发送预约时刻。
func (q *OfficialQQSendQuota) reserve(targetID string) (time.Time, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	now := time.Now().In(officialQQTimeZone)

	// 每日计数按UTC+8日期重置
	day := now.Format("2006-01-02")
	if day != q.dailyDay {
		q.dailyDay = day
		q.dailyCount = make(map[string]int)
	}
	if q.dailyCount[targetID] >= officialQQDailyLimit {
		return time.Time{}, fmt.Errorf("对 %s 的主动消息已达当日上限(%d条)", targetID, officialQQDailyLimit)
	}

	// 取两个窗口都允许的最早时刻
	t := now
	rel := q.relStamps[targetID]
	if len(rel) >= officialQQRelationLimit {
		if c := rel[len(rel)-officialQQRelationLimit].Add(officialQQRelationPeriod); c.After(t) {
			t = c
		}
	}
	if len(q.botStamps) >= q.botLimit {
		if c := q.botStamps[len(q.botStamps)-q.botLimit].Add(q.botPeriod); c.After(t) {
			t = c
		}
	}

	if t.Sub(now) > officialQQMaxQueueDelay {
		return time.Time{}, fmt.Errorf("对 %s 的主动消息排队等待超过 %v，放弃发送", targetID, officialQQMaxQueueDelay)
	}

	// 提交预约
	rel = append(rel, t)
	if len(rel) > officialQQRelationLimit {
		rel = rel[len(rel)-officialQQRelationLimit:]
	}
	q.relStamps[targetID] = rel

	q.botStamps = append(q.botStamps, t)
	if len(q.botStamps) > q.botLimit {
		q.botStamps = q.botStamps[len(q.botStamps)-q.botLimit:]
	}

	q.dailyCount[targetID]++

	// 防止关系级记录无限增长，剔除窗口早已滑过的目标
	if len(q.relStamps) > officialQQRelationMapLimit {
		for id, stamps := range q.relStamps {
			if len(stamps) == 0 || now.Sub(stamps[len(stamps)-1]) > officialQQRelationPeriod {
				delete(q.relStamps, id)
			}
		}
	}

	return t, nil
}

// acquire 阻塞直到 targetID 可以发送一条主动消息；支持 Context 取消
func (q *OfficialQQSendQuota) acquire(ctx context.Context, targetID string) error {
	t, err := q.reserve(targetID)
	if err != nil {
		return err
	}
	d := time.Until(t)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (pa *PlatformAdapterOfficialQQ) initSendQuota() {
	pa.sendQuotaOnce.Do(func() {
		pa.c2cSendQuota = &OfficialQQSendQuota{
			botLimit:   officialQQC2CBotLimit,
			botPeriod:  officialQQC2CBotPeriod,
			relStamps:  make(map[string][]time.Time),
			dailyCount: make(map[string]int),
		}
		pa.groupSendQuota = &OfficialQQSendQuota{
			botLimit:   officialQQGroupBotLimit,
			botPeriod:  officialQQGroupBotPeriod,
			relStamps:  make(map[string][]time.Time),
			dailyCount: make(map[string]int),
		}
	})
}

// waitC2CActiveQuota 主动单聊消息排队限流，返回错误时应放弃发送
func (pa *PlatformAdapterOfficialQQ) waitC2CActiveQuota(ctx context.Context, userOpenID string) error {
	pa.initSendQuota()
	return pa.c2cSendQuota.acquire(ctx, userOpenID)
}

// waitGroupActiveQuota 主动群聊消息排队限流，返回错误时应放弃发送
func (pa *PlatformAdapterOfficialQQ) waitGroupActiveQuota(ctx context.Context, groupOpenID string) error {
	pa.initSendQuota()
	return pa.groupSendQuota.acquire(ctx, groupOpenID)
}

func (pa *PlatformAdapterOfficialQQ) SendToGroup(ctx *MsgContext, uid string, text string, flag string) {
	groupId, idType := pa.mustExtractID(uid)

	maxLen := 900
	totalLen := len(text)
	if totalLen > 900*5 {
		maxLen = totalLen/5 + 50
		if maxLen > 2800 {
			maxLen = 2800
		}
	}
	textList := utils.SplitLongText(text, maxLen, utils.DefaultSplitPaginationHint)
	if !pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown {
		if len(textList) > officialQQPassiveMsgLimit {
			textList = textList[:officialQQPassiveMsgLimit]
		}
	}

	units, hasMedia := officialQQSplitTextList(textList)

	var activeCtx *MsgContext = nil
	var activeRowID = ""
	if ctx != nil && ctx.Group != nil && ctx.Group.GroupID == uid {
		activeRowID, _ = VarGetValueStr(ctx, "$tMsgID")
		if activeRowID == "" {
			activeRowID, _ = VarGetValueStr(ctx, "$tEventID")
		}
		if activeRowID != "" {
			activeCtx = ctx
		}
	}

	if pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown && len(textList) > 1 && !hasMedia {
		cacheID := generateCacheID()
		pa.addToPaginationCache(cacheID, stripOfficialQQNameCardFromPages(officialQQNameCardLineOf(ctx), textList))

		keyboardObj := pa.buildPaginationKeyboard(cacheID, 0, len(textList))

		switch idType {
		case OpenQQGroupOpenid:
			msg, err := pa.sendQQGroupMsgRaw(activeCtx, activeRowID, groupId, textList[0], keyboardObj)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "group",
					Message:     textList[0],
					GroupID:     uid,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
		case OpenQQCHChannel:
			msg, err := pa.sendQQChannelMsgRaw(activeCtx, activeRowID, groupId, textList[0], keyboardObj)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "group",
					Message:     textList[0],
					GroupID:     uid,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
		default:
			pa.EndPoint.Session.Parent.Logger.Errorf("official qq 发送群聊消息失败：错误的群聊id[%s]类型-%d", uid, idType)
		}
		return
	}

	if pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown && len(units) > officialQQPassiveMsgLimit {
		firstPage, tail, keyboardObj := pa.packAndCacheBatchPages(units, officialQQNameCardLineOf(ctx))
		pa.sendBatchFirstPage(ctx, activeCtx, uid, idType, groupId, groupId, firstPage, tail, keyboardObj)
		return
	}

	if !pa.EndPoint.Session.Parent.Config.OfficialQQUseMarkdown {
		for _, t := range textList {
			switch idType {
			case OpenQQGroupOpenid:
				msg, err := pa.sendQQGroupMsgRaw(activeCtx, activeRowID, groupId, t, nil)
				if err == nil && msg != nil {
					pa.EndPoint.Session.OnMessageSend(ctx, &Message{
						Platform:    "QQ",
						MessageType: "group",
						Message:     t,
						GroupID:     uid,
						Sender: SenderBase{
							UserID:   pa.EndPoint.UserID,
							Nickname: pa.EndPoint.Nickname,
						},
						RawID: msg.ID,
					}, flag)
				}
			case OpenQQCHChannel:
				msg, err := pa.sendQQChannelMsgRaw(activeCtx, activeRowID, groupId, t, nil)
				if err == nil && msg != nil {
					pa.EndPoint.Session.OnMessageSend(ctx, &Message{
						Platform:    "QQ",
						MessageType: "group",
						Message:     t,
						GroupID:     uid,
						Sender: SenderBase{
							UserID:   pa.EndPoint.UserID,
							Nickname: pa.EndPoint.Nickname,
						},
						RawID: msg.ID,
					}, flag)
				}
			default:
				pa.EndPoint.Session.Parent.Logger.Errorf("official qq 发送群聊消息失败：错误的群聊id[%s]类型-%d", uid, idType)
				return
			}
		}
		return
	}

	for _, u := range units {
		switch idType {
		case OpenQQGroupOpenid:
			msg, err := pa.sendQQGroupMsgRaw(activeCtx, activeRowID, groupId, u.text, nil)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "group",
					Message:     u.text,
					GroupID:     uid,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
		case OpenQQCHChannel:
			msg, err := pa.sendQQChannelMsgRaw(activeCtx, activeRowID, groupId, u.text, nil)
			if err == nil && msg != nil {
				pa.EndPoint.Session.OnMessageSend(ctx, &Message{
					Platform:    "QQ",
					MessageType: "group",
					Message:     u.text,
					GroupID:     uid,
					Sender: SenderBase{
						UserID:   pa.EndPoint.UserID,
						Nickname: pa.EndPoint.Nickname,
					},
					RawID: msg.ID,
				}, flag)
			}
		default:
			pa.EndPoint.Session.Parent.Logger.Errorf("official qq 发送群聊消息失败：错误的群聊id[%s]类型-%d", uid, idType)
			return
		}
	}
}

func (pa *PlatformAdapterOfficialQQ) sendQQGroupMsgRaw(ctx *MsgContext, rowMsgID, groupID string, text string, keyboardObj *keyboard.MessageKeyboard) (*dto.Message, error) {
	qctx := context.Background()
	elems := message.ConvertStringMessage(text)
	var (
		content string
		msgRef  *dto.MessageReference
	)

	toCreate := pa.initMessageToCreate(ctx, rowMsgID)

	var lastRes *dto.Message
	var lastErr error

	sendCurrent := func(isFinal bool) {
		pa.finalizeMessageToCreate(toCreate, content, keyboardObj, isFinal)
		if toCreate.Media == nil && toCreate.Content == "" && toCreate.Markdown == nil && toCreate.MessageReference == nil {
			return
		}
		// 主动消息排队限流
		if toCreate.MsgID == "" && toCreate.EventID == "" {
			if err := pa.waitGroupActiveQuota(qctx, groupID); err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送群聊消息失败：" + err.Error())
				lastErr = err
				return
			}
		}
		res, err := pa.Api.PostGroupMessage(qctx, groupID, toCreate)
		if err != nil {
			pa.EndPoint.Session.Parent.Logger.Error("official qq 发送群聊消息失败：" + err.Error())
			lastErr = err
		} else {
			lastRes = res
		}
	}

	for _, element := range elems {
		switch elem := element.(type) {
		case *message.TextElement:
			content += rewriteOfficialQQGroupAtTags(textLinkStrip(elem.Content), func(target string) string {
				return normalizeOfficialQQGroupAtTarget(pa.UIN, target)
			})
		case *message.ReplyElement:
			msgRef = &dto.MessageReference{
				MessageID:             elem.ReplySeq,
				IgnoreGetMessageError: true,
			}
			toCreate.MessageReference = msgRef
		case *message.AtElement:
			target := normalizeOfficialQQGroupAtTarget(pa.UIN, elem.Target)
			content += renderOfficialQQGroupAtTarget(target)
		case *message.ImageElement:
			media, err := pa.uploadGroupMedia(qctx, groupID, elem.File, 1)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送群聊消息时，准备图片信息失败：" + err.Error())
				continue
			}

			if toCreate.Media != nil {
				sendCurrent(false)
				content = ""
				toCreate = pa.initMessageToCreate(ctx, rowMsgID)
				toCreate.MessageReference = msgRef
			}

			toCreate.MsgType = 7
			toCreate.Media = media
		case *message.RecordElement:
			media, err := pa.uploadGroupMedia(qctx, groupID, elem.File, 3)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送群聊消息时，准备语音信息失败：" + err.Error())
				continue
			}

			if toCreate.Media != nil {
				sendCurrent(false)
				content = ""
				toCreate = pa.initMessageToCreate(ctx, rowMsgID)
				toCreate.MessageReference = msgRef
			}

			toCreate.MsgType = 7
			toCreate.Media = media
		case *message.FileElement:
			media, err := pa.uploadGroupMedia(qctx, groupID, elem, 4)
			if err != nil {
				pa.EndPoint.Session.Parent.Logger.Error("official qq 发送群聊消息时，准备文件信息失败：" + err.Error())
				continue
			}

			if toCreate.Media != nil {
				sendCurrent(false)
				content = ""
				toCreate = pa.initMessageToCreate(ctx, rowMsgID)
				toCreate.MessageReference = msgRef
			}

			toCreate.MsgType = 7
			toCreate.Media = media
		}
	}

	sendCurrent(true)
	return lastRes, lastErr
}

func (pa *PlatformAdapterOfficialQQ) sendQQChannelMsgRaw(ctx *MsgContext, rowMsgID, channelID string, text string, keyboardObj *keyboard.MessageKeyboard) (*dto.Message, error) {
	qctx := context.Background()
	elems := message.ConvertStringMessage(text)
	var (
		content string
		msgRef  *dto.MessageReference
	)

	for _, elem := range elems {
		switch e := elem.(type) {
		case *message.TextElement:
			content += textLinkStrip(e.Content)
		case *message.AtElement:
			target := strings.TrimPrefix(e.Target, "OpenQQCH:")
			target = strings.TrimPrefix(target, "QQ:")
			if target == "all" {
				content += "<qqbot-at-everyone />"
			} else {
				content += fmt.Sprintf("<qqbot-at-user id=\"%s\" />", target)
			}
		case *message.ImageElement:
		case *message.ReplyElement:
			msgRef = &dto.MessageReference{
				MessageID:             e.ReplySeq,
				IgnoreGetMessageError: true,
			}
		}
	}

	toCreate := pa.initMessageToCreate(ctx, rowMsgID)
	toCreate.MessageReference = msgRef
	pa.finalizeMessageToCreate(toCreate, content, keyboardObj, true)

	res, err := pa.Api.PostMessage(qctx, channelID, toCreate)
	if err != nil {
		pa.EndPoint.Session.Parent.Logger.Error("official qq 发送频道消息失败：" + err.Error())
	}
	return res, err
}

func (pa *PlatformAdapterOfficialQQ) GetGroupInfoAsync(groupID string) {
	// 警告太频繁了，拿掉
	// pa.EndPoint.Session.Parent.Logger.Infof("official qq 更新群信息失败：不支持该功能")
}

func formatDiceIDOfficialQQCh(userID string) string {
	return fmt.Sprintf("OpenQQCH:%s", userID)
}

func formatDiceIDOfficialQQChGuild(guildID string) string {
	return fmt.Sprintf("OpenQQCH-Guild:%s", guildID)
}

func formatDiceIDOfficialQQChannel(guildID, channelID string) string {
	return fmt.Sprintf("OpenQQCH-Channel:%s-%s", guildID, channelID)
}

const officialQQUserIDPrefix = "OpenQQ:"

func formatDiceIDOfficialQQ(uin string) string {
	return fmt.Sprintf("%s%s", officialQQUserIDPrefix, uin)
}

func extractOfficialQQUINFromUserID(userID string) (string, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(userID), officialQQUserIDPrefix)
	if !ok {
		return "", false
	}
	raw = strings.TrimSpace(raw)
	return raw, raw != ""
}

func formatDiceIDOfficialQQGroupOpenID(uin, groupOpenID string) string {
	// 官方QQ群ID格式
	return fmt.Sprintf("OpenQQ-Group:%s-%s", uin, groupOpenID)
}

func formatDiceIDOfficialQQMemberOpenID(uin, _ string, memberOpenID string) string {
	// 官方QQ群成员ID格式
	return fmt.Sprintf("%s%s-%s", officialQQUserIDPrefix, uin, memberOpenID)
}

func normalizeOfficialQQGroupAtTarget(uin, target string) string {
	target = strings.TrimSpace(target)
	target = strings.TrimPrefix(target, officialQQUserIDPrefix)
	target = strings.TrimPrefix(target, "QQ:")
	if uin != "" {
		target = strings.TrimPrefix(target, uin+"-")
	}
	return target
}

func (pa *PlatformAdapterOfficialQQ) populateGroupMentionedInfo(msg *Message, mentions []*dto.User) {
	for _, mentioned := range mentions {
		if mentioned == nil {
			continue
		}
		memberOpenID := strings.TrimSpace(mentioned.MemberOpenID)
		if memberOpenID == "" {
			memberOpenID = strings.TrimSpace(mentioned.ID)
		}
		nickname := strings.TrimSpace(mentioned.Username)
		if memberOpenID == "" || nickname == "" {
			continue
		}
		if msg.MentionedInfo == nil {
			msg.MentionedInfo = map[string]string{}
		}

		// 官方 QQ 的消息正文仍使用裸 MemberOpenID，而人物卡使用规范 ID；
		// 同时记录两种键，让旧字符串解析和未来的消息段解析都能取得昵称。
		msg.MentionedInfo[officialQQUserIDPrefix+memberOpenID] = nickname
		msg.MentionedInfo[formatDiceIDOfficialQQMemberOpenID(pa.UIN, "", memberOpenID)] = nickname
	}
}

// normalizeDiceIDOfficialQQMentionUserID converts the bare MemberOpenID carried
// by an official QQ mention into the canonical user ID used by player cards.
// Mentions currently arrive as OpenQQ:<MemberOpenID>, while senders and stored
// attributes use OpenQQ:<UIN>-<MemberOpenID>.
func normalizeDiceIDOfficialQQMentionUserID(uin, userID string) string {
	raw, ok := strings.CutPrefix(userID, officialQQUserIDPrefix)
	if !ok || uin == "" || raw == "" {
		return userID
	}

	// Keep endpoint IDs and already-normalized user IDs unchanged.
	if raw == uin || strings.HasPrefix(raw, uin+"-") {
		return userID
	}
	return formatDiceIDOfficialQQMemberOpenID(uin, "", raw)
}

func formatDiceIDOfficialQQUserOpenID(uin, userOpenID string) string {
	// 官方QQ单聊用户ID格式
	return fmt.Sprintf("%s%s-%s", officialQQUserIDPrefix, uin, userOpenID)
}

type OpenQQIDType = int

const (
	OpenQQUnknown OpenQQIDType = iota

	OpenQQUser
	OpenQQGroupOpenid
	OpenQQGroupMemberOpenid
	OpenQQUserOpenid

	OpenQQCHUser
	OpenQQCHGuild
	OpenQQCHChannel
)

func (pa *PlatformAdapterOfficialQQ) mustExtractID(text string) (string, OpenQQIDType) {
	id, _, idType := pa.mustExtractTwoID(text)
	return id, idType
}

func (pa *PlatformAdapterOfficialQQ) mustExtractTwoID(text string) (string, string, OpenQQIDType) {
	if raw, ok := strings.CutPrefix(text, "OpenQQ-Group:"); ok {
		groupOpenID, ok := strings.CutPrefix(raw, pa.UIN+"-")
		if pa.UIN == "" || !ok || groupOpenID == "" {
			return "", "", OpenQQUnknown
		}
		return groupOpenID, "", OpenQQGroupOpenid
	}
	if raw, ok := strings.CutPrefix(text, officialQQUserIDPrefix); ok {
		if pa.UIN != "" && raw == pa.UIN {
			return raw, "", OpenQQUser
		}
		userOpenID, ok := strings.CutPrefix(raw, pa.UIN+"-")
		if pa.UIN == "" || !ok || userOpenID == "" {
			return "", "", OpenQQUnknown
		}
		return userOpenID, "", OpenQQUserOpenid
	}
	if strings.HasPrefix(text, "OpenQQCH:") {
		return text[len("OpenQQCH:"):], "", OpenQQCHUser
	}
	if strings.HasPrefix(text, "OpenQQCH-Guild:") {
		return text[len("OpenQQCH-Guild:"):], "", OpenQQCHGuild
	}
	if strings.HasPrefix(text, "OpenQQCH-Channel:") {
		temp := text[len("OpenQQCH-Channel:"):]
		lst := strings.Split(temp, "-")
		return lst[1], lst[0], OpenQQCHChannel
	}
	return "", "", OpenQQUnknown
}

func (pa *PlatformAdapterOfficialQQ) SendFileToPerson(ctx *MsgContext, uid string, path string, flag string) {
	if path == "" {
		pa.EndPoint.Session.Parent.Logger.Error("official qq 发送私聊文件失败：文件路径为空")
		return
	}
	parsed, err := url.Parse(path)
	if err == nil && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")) {
		pa.SendToPerson(ctx, uid, fmt.Sprintf("[CQ:file,url=%s]", message.EscapeCQParam(path)), flag)
	} else {
		pa.SendToPerson(ctx, uid, fmt.Sprintf("[CQ:file,file=%s]", message.EscapeCQParam(path)), flag)
	}
}

func (pa *PlatformAdapterOfficialQQ) SendFileToGroup(ctx *MsgContext, uid string, path string, flag string) {
	if path == "" {
		pa.EndPoint.Session.Parent.Logger.Error("official qq 发送群聊文件失败：文件路径为空")
		return
	}
	parsed, err := url.Parse(path)
	if err == nil && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")) {
		pa.SendToGroup(ctx, uid, fmt.Sprintf("[CQ:file,url=%s]", message.EscapeCQParam(path)), flag)
	} else {
		pa.SendToGroup(ctx, uid, fmt.Sprintf("[CQ:file,file=%s]", message.EscapeCQParam(path)), flag)
	}
}

func (pa *PlatformAdapterOfficialQQ) QuitGroup(_ *MsgContext, _ string) {
	pa.EndPoint.Session.Parent.Logger.Error("official qq 退出群组失败：不支持该功能")
}

func (pa *PlatformAdapterOfficialQQ) SetGroupCardName(_ *MsgContext, _ string) {
	pa.EndPoint.Session.Parent.Logger.Error("official qq 修改名片失败：不支持该功能")
}

func (pa *PlatformAdapterOfficialQQ) MemberBan(_ string, _ string, _ int64) {
	pa.EndPoint.Session.Parent.Logger.Error("official qq 禁言用户失败：不支持该功能")
}

func (pa *PlatformAdapterOfficialQQ) MemberKick(_ string, _ string) {
	pa.EndPoint.Session.Parent.Logger.Error("official qq 踢出用户失败：不支持该功能")
}

func (pa *PlatformAdapterOfficialQQ) EditMessage(_ *MsgContext, _, _ string) {}

func (pa *PlatformAdapterOfficialQQ) RecallMessage(_ *MsgContext, _ string) {}

// ServeWebhook 启动Webhook模式（已整合到Serve中，保留作为兼容接口）
func (pa *PlatformAdapterOfficialQQ) ServeWebhook() int {
	return pa.Serve()
}

// newOfficialQQWebhookHandler 使用 botgo 的 webhook handler 处理回调。
// 群聊和单聊按完整请求进入分发的顺序入队，转发读取和日志导出在会话队列中执行。
func newOfficialQQWebhookHandler(pa *PlatformAdapterOfficialQQ, onError func(error)) http.Handler {
	const maxBody = 2 << 20 // botgo webhook 的默认请求上限
	// 同一条官方事件可能被重复推送；TTL 去重覆盖重试窗口并限制缓存条目数。
	pa.webhookDeduper = qqwebhook.NewTTLDeduper(10*time.Minute, 4096)
	options := qqwebhook.HandlerOptions{
		Credentials: &qqtoken.QQBotCredentials{
			AppID:     pa.AppID,
			AppSecret: pa.AppSecret,
		},
		AckMode:      qqwebhook.AckAsync,
		Deduper:      pa.webhookDeduper,
		ErrorHandler: onError,
		MaxBodyBytes: maxBody,
	}
	async := qqwebhook.NewHandler(options)
	options.AckMode = qqwebhook.AckSync
	chat := qqwebhook.NewHandler(options)
	var intake logFWQueue
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			async.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			http.Error(w, "read body failed", http.StatusRequestEntityTooLarge)
			return
		}
		intake.inOrder(func() {
			r.Body = io.NopCloser(bytes.NewReader(body))
			switch dto.EventType(gjson.GetBytes(body, "t").String()) {
			case dto.EventGroupAtMessageCreate, dto.EventGroupMessageCreate, dto.EventC2CMessageCreate:
				chat.ServeHTTP(w, r)
			default:
				async.ServeHTTP(w, r)
			}
		})()
	})
}

type C2CRichMediaMessage struct {
	FileType   int    `json:"file_type"`
	URL        string `json:"url,omitempty"`
	SrvSendMsg bool   `json:"srv_send_msg"`
	FileData   []byte `json:"file_data,omitempty"`
}

func (msg *C2CRichMediaMessage) GetEventID() string {
	return ""
}

func (msg *C2CRichMediaMessage) GetSendType() dto.SendType {
	return dto.RichMedia
}

func isLocalOrNonPublic(urlStr string) bool {
	if urlStr == "" {
		return true
	}
	if !strings.HasPrefix(urlStr, "http://") && !strings.HasPrefix(urlStr, "https://") {
		return true
	}
	u, err := url.Parse(urlStr)
	if err != nil {
		return true
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
			return true
		}
	} else if host == "localhost" {
		return true
	}
	return false
}

func getElementBytes(elem *message.FileElement) ([]byte, error) {
	if elem == nil {
		return nil, errors.New("nil element")
	}
	// 限制文件大小在50MB以下，与 message.maxFileSize 保持一致
	const maxLimit = 50 * 1024 * 1024

	readLimitBytes := func(r io.Reader) ([]byte, error) {
		limitedReader := io.LimitReader(r, maxLimit+1)
		data, err := io.ReadAll(limitedReader)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxLimit {
			return nil, errors.New("file size exceeds the maximum limit of 50MB")
		}
		return data, nil
	}

	if elem.Stream != nil {
		if seeker, ok := elem.Stream.(io.ReadSeeker); ok {
			_, _ = seeker.Seek(0, io.SeekStart)
		}
		return readLimitBytes(elem.Stream)
	}
	pathOrUrl := elem.URL
	if pathOrUrl == "" {
		pathOrUrl = elem.File
	}
	if pathOrUrl == "" {
		return nil, errors.New("no file path or url")
	}
	fileElem, err := message.FilepathToFileElement(pathOrUrl)
	if err != nil {
		return nil, err
	}
	if fileElem.Stream == nil {
		return nil, errors.New("failed to get stream")
	}
	return readLimitBytes(fileElem.Stream)
}

func appendAttachmentsToMessage(msg *Message, attachments []*dto.MessageAttachment) {
	for _, attach := range attachments {
		if attach.URL != "" {
			if strings.HasPrefix(attach.ContentType, "image/") {
				msg.Message += fmt.Sprintf("[CQ:image,file=%s]", attach.URL)
			} else if strings.HasPrefix(attach.ContentType, "voice") || attach.ContentType == "voice" {
				msg.Message += fmt.Sprintf("[CQ:record,file=%s]", attach.URL)
			} else if strings.HasPrefix(attach.ContentType, "video/") {
				msg.Message += fmt.Sprintf("[CQ:video,file=%s]", attach.URL)
			} else {
				ext := strings.ToLower(filepath.Ext(attach.FileName))
				if ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".gif" || ext == ".bmp" || ext == ".webp" {
					msg.Message += fmt.Sprintf("[CQ:image,file=%s]", attach.URL)
				} else {
					msg.Message += fmt.Sprintf("[CQ:file,file=%s]", attach.URL)
				}
			}
		}
	}
}

func (pa *PlatformAdapterOfficialQQ) parseBotSelfOpenID(event *dto.WSPayload) string {
	if event == nil || len(event.RawMessage) == 0 {
		return ""
	}
	type rawMention struct {
		ID    string `json:"id"`
		IsYou bool   `json:"is_you"`
	}
	type rawData struct {
		Mentions []rawMention `json:"mentions"`
	}
	type rawPayload struct {
		Data rawData `json:"data"`
		D    rawData `json:"d"`
	}
	var payload rawPayload
	if err := json.Unmarshal(event.RawMessage, &payload); err == nil {
		var mentions []rawMention
		if len(payload.Data.Mentions) > 0 {
			mentions = payload.Data.Mentions
		} else {
			mentions = payload.D.Mentions
		}
		for _, m := range mentions {
			if m.IsYou {
				return m.ID
			}
		}
	}
	return ""
}

// ============================================================
// QQ官方机器人扫码登录（第三方 Agent 接入）
// 参考 https://bot.q.qq.com/wiki/agent-qqbot/#第三方-agent-接入
// ============================================================

// QQ官方机器人扫码登录相关常量
const (
	qqBotCreateBindTaskURL = "https://q.qq.com/lite/create_bind_task"
	qqBotPollBindResultURL = "https://q.qq.com/lite/poll_bind_result"
	qqBotConnectPageURL    = "https://q.qq.com/qqbot/openclaw/connect.html"

	// 扫码绑定任务状态
	qqBotBindStatusNone     = 0 // 未知/初始
	qqBotBindStatusPending  = 1 // 等待扫码确认
	qqBotBindStatusComplete = 2 // 扫码完成
	qqBotBindStatusExpired  = 3 // 二维码已过期

	qqBotBindTaskTimeout = 10 * time.Second // 单次HTTP请求超时
)

// OfficialQQLoginState 扫码登录状态（参考 milky 的 MilkyLoginState）
type OfficialQQLoginState int64

const (
	OfficialQQLoginStateInit             OfficialQQLoginState = iota // 初始
	OfficialQQLoginStateQRWaitingForScan                             // 等待扫码
	OfficialQQLoginStateQRScanned                                    // 已扫码，等待确认（暂未细分使用）
	OfficialQQLoginStateConnecting                                   // 扫码成功，正在连接
	OfficialQQLoginStateFailed                                       // 失败/取消
)

// QQOfficialQrLoginSession 单次扫码登录会话
type QQOfficialQrLoginSession struct {
	ID        string
	TaskID    string
	Key       string // base64 编码的 32 字节随机密钥
	Source    string // 接入平台标识
	QrURL     string // 当前二维码对应的 URL
	CreatedAt time.Time
	mu        sync.Mutex
}

// clearQrLoginState 清理扫码登录相关状态
func (pa *PlatformAdapterOfficialQQ) clearQrLoginState() {
	pa.qrMu.Lock()
	defer pa.qrMu.Unlock()
	pa.QrLoginState = OfficialQQLoginStateInit
	pa.QrURL = ""
	pa.QrCodeData = nil
	pa.qrSession = nil
}

// markQrLoginFailed 标记扫码登录失败并清理会话
func (pa *PlatformAdapterOfficialQQ) markQrLoginFailed() {
	pa.qrMu.Lock()
	defer pa.qrMu.Unlock()
	pa.QrLoginState = OfficialQQLoginStateFailed
	pa.QrURL = ""
	pa.QrCodeData = nil
	pa.qrSession = nil
}

// qqBotGenerateBindKey 生成 32 字节随机密钥并 base64 编码
func qqBotGenerateBindKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := crand.Read(buf); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf), nil
}

// qqBotBuildConnectURL 构造二维码扫描对应的 URL
func qqBotBuildConnectURL(taskID, source string) string {
	return fmt.Sprintf("%s?task_id=%s&source=%s&_wv=2",
		qqBotConnectPageURL,
		url.QueryEscape(taskID),
		url.QueryEscape(source),
	)
}

// qqBotCreateBindTask 创建绑定任务
func qqBotCreateBindTask() (taskID string, key string, err error) {
	key, err = qqBotGenerateBindKey()
	if err != nil {
		return "", "", fmt.Errorf("生成密钥失败: %w", err)
	}

	reqBody, _ := json.Marshal(map[string]string{"key": key})
	resp, err := qqBotHttpPost(qqBotCreateBindTaskURL, reqBody)
	if err != nil {
		return "", "", fmt.Errorf("创建绑定任务失败: %w", err)
	}

	var result struct {
		RetCode int    `json:"retcode"`
		Msg     string `json:"msg"`
		Data    struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return "", "", fmt.Errorf("解析创建任务响应失败: %w", err)
	}
	if result.RetCode != 0 {
		msg := result.Msg
		if msg == "" {
			msg = "create_bind_task failed"
		}
		return "", "", errors.New(msg)
	}
	if result.Data.TaskID == "" {
		return "", "", errors.New("create_bind_task: missing task_id")
	}
	return result.Data.TaskID, key, nil
}

// qqBotBindResult 轮询绑定结果
type qqBotBindResult struct {
	Status           int    // 绑定状态
	BotAppID         string // 机器人 AppID
	BotEncryptSecret string // 加密的 AppSecret
	UserOpenID       string // 扫码用户 openid
}

func qqBotPollBindResult(taskID string) (*qqBotBindResult, error) {
	reqBody, _ := json.Marshal(map[string]string{"task_id": taskID})
	resp, err := qqBotHttpPost(qqBotPollBindResultURL, reqBody)
	if err != nil {
		return nil, fmt.Errorf("轮询绑定结果失败: %w", err)
	}

	var result struct {
		RetCode int    `json:"retcode"`
		Msg     string `json:"msg"`
		Data    struct {
			Status           int    `json:"status"`
			BotAppID         any    `json:"bot_appid"`
			BotEncryptSecret string `json:"bot_encrypt_secret"`
			UserOpenID       string `json:"user_openid"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return nil, fmt.Errorf("解析轮询响应失败: %w", err)
	}
	if result.RetCode != 0 {
		msg := result.Msg
		if msg == "" {
			msg = "poll_bind_result failed"
		}
		return nil, errors.New(msg)
	}

	return &qqBotBindResult{
		Status:           result.Data.Status,
		BotAppID:         fmt.Sprintf("%v", result.Data.BotAppID),
		BotEncryptSecret: result.Data.BotEncryptSecret,
		UserOpenID:       result.Data.UserOpenID,
	}, nil
}

// qqBotDecryptSecret 使用 AES-256-GCM 解密 AppSecret
// key 为 base64 编码的 32 字节密钥；encryptedSecret 为 base64 编码的
// nonce(12B) || ciphertext || tag(16B)
func qqBotDecryptSecret(encryptedSecret, key string) (string, error) {
	keyBytes, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return "", fmt.Errorf("解码密钥失败: %w", err)
	}
	if len(keyBytes) != 32 {
		return "", fmt.Errorf("密钥长度非法: %d", len(keyBytes))
	}

	data, err := base64.StdEncoding.DecodeString(encryptedSecret)
	if err != nil {
		return "", fmt.Errorf("解码密文失败: %w", err)
	}
	if len(data) < 12+16 {
		return "", errors.New("密文长度不足")
	}

	nonce := data[:12]
	tag := data[len(data)-16:]
	ciphertext := data[12 : len(data)-16]

	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return "", fmt.Errorf("创建 AES cipher 失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("创建 GCM 失败: %w", err)
	}

	// Go 的 GCM.Open 期望 ciphertext || tag
	ct := make([]byte, 0, len(ciphertext)+len(tag))
	ct = append(ct, ciphertext...)
	ct = append(ct, tag...)

	plaintext, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", fmt.Errorf("解密失败: %w", err)
	}
	return string(plaintext), nil
}

// qqBotHttpPost 发送 JSON POST 请求
func qqBotHttpPost(url string, body []byte) ([]byte, error) {
	client := &http.Client{Timeout: qqBotBindTaskTimeout}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req) // #nosec G704 -- the URL is one of the fixed QQ bot endpoints.
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	return io.ReadAll(resp.Body)
}

func removeOfficialQQEndpoint(session *IMSession, target *EndPointInfo) {
	if session == nil || target == nil {
		return
	}
	next := make([]*EndPointInfo, 0, len(session.EndPoints))
	for _, ep := range session.EndPoints {
		if ep != target {
			next = append(next, ep)
		}
	}
	session.EndPoints = next
}

func (pa *PlatformAdapterOfficialQQ) failQrLogin(logMsg string, err error) {
	ep := pa.EndPoint
	d := ep.Session.Parent
	log := d.Logger
	if err != nil {
		log.Error(logMsg, err)
	} else {
		log.Error(logMsg)
	}
	// 扫码流程失败后必须清掉 Ctx，否则 SetEnable/Serve 会认为会话仍在运行，
	// 导致后续点击“启用”只改状态而不真正启动连接。
	pa.stopSessionContext()
	pa.DiceServing = false
	pa.markQrLoginFailed()
	ep.State = 3
	ep.Enable = false
	d.LastUpdatedTime = time.Now().Unix()
	d.Save(false)
}

// serveQrLogin 在 adapter 内执行扫码登录全流程：
//   - 生成二维码后写入 QrCodeData，状态置为 QRWaitingForScan
//   - 二维码过期自动刷新
//   - 扫码成功后落盘凭据、显式探测、检查重复账号，再启动连接
//   - 失败/取消置状态为 Failed
func (pa *PlatformAdapterOfficialQQ) serveQrLogin(source string) {
	ep := pa.EndPoint
	d := ep.Session.Parent
	log := d.Logger

	pa.qrMu.Lock()
	pa.QrLoginState = OfficialQQLoginStateInit
	pa.qrMu.Unlock()

	// 启动扫码会话
	taskID, key, err := qqBotCreateBindTask()
	if err != nil {
		pa.failQrLogin("official qq 创建扫码任务失败: ", err)
		return
	}

	session := &QQOfficialQrLoginSession{
		ID:        uuid.New().String(),
		TaskID:    taskID,
		Key:       key,
		Source:    source,
		QrURL:     qqBotBuildConnectURL(taskID, source),
		CreatedAt: time.Now(),
	}

	qrCodeData, err := qrcode.Encode(session.QrURL, qrcode.Medium, 256)
	if err != nil {
		pa.failQrLogin("official qq 生成二维码失败: ", err)
		return
	}

	pa.qrMu.Lock()
	pa.qrSession = session
	pa.QrURL = session.QrURL
	pa.QrCodeData = qrCodeData
	pa.QrLoginState = OfficialQQLoginStateQRWaitingForScan
	pa.qrMu.Unlock()
	log.Info("official qq 扫码二维码已就绪")

	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-pa.Ctx.Done():
				return
			case <-ticker.C:
			}

			pa.qrMu.Lock()
			curSession := pa.qrSession
			pa.qrMu.Unlock()
			if curSession == nil {
				return
			}

			curSession.mu.Lock()
			result, perr := qqBotPollBindResult(curSession.TaskID)
			if perr != nil {
				curSession.mu.Unlock()
				log.Debugf("official qq 轮询扫码状态失败: %v", perr)
				continue
			}

			switch result.Status {
			case qqBotBindStatusComplete:
				pa.AppID = strings.TrimSpace(result.BotAppID)
				curSession.mu.Unlock()
				if pa.AppID == "" {
					pa.failQrLogin("official qq 扫码结果缺少 AppID: ", nil)
					return
				}

				secret, derr := qqBotDecryptSecret(result.BotEncryptSecret, curSession.Key)
				if derr != nil {
					pa.failQrLogin("official qq 解密 AppSecret 失败: ", derr)
					return
				}
				pa.AppSecret = secret
				pa.qrMu.Lock()
				pa.QrLoginState = OfficialQQLoginStateConnecting
				pa.QrURL = ""
				pa.QrCodeData = nil
				pa.qrSession = nil
				pa.qrMu.Unlock()
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)
				log.Infof("official qq 扫码成功，AppID=%s，开始探测凭据", pa.AppID)

				// 停止扫码 context；后续探测与 connect 使用独立生命周期
				pa.stopSessionContext()

				probeCtx, probeCancel := context.WithTimeout(context.Background(), 15*time.Second)
				probe, probeErr := ProbeOfficialQQAccount(probeCtx, pa.AppID, pa.AppSecret)
				probeCancel()
				if probeErr != nil {
					pa.failQrLogin("official qq 扫码后凭据探测失败: ", probeErr)
					return
				}

				existing := FindOfficialQQEndpointByUIN(d.ImSession, probe.UIN, ep.ID)
				if existing != nil {
					log.Infof("official qq 扫码账号重复，准备替换已有端点: UIN=%s temporaryID=%s", probe.UIN, ep.ID)
					existingAdapter, replaceErr := replaceOfficialQQCredentials(existing, pa, probe)
					if replaceErr != nil {
						pa.failQrLogin("official qq 替换已有账号失败: ", replaceErr)
						return
					}
					reloginOK := existingAdapter.DoRelogin()
					if !reloginOK {
						log.Errorf("official qq 替换后重连已有端点失败: UIN=%s", probe.UIN)
					} else {
						log.Infof("official qq 重复账号替换成功，已有端点已开始重连: UIN=%s", probe.UIN)
					}
					pa.AppID = ""
					pa.AppSecret = ""
					pa.UIN = ""
					ep.UserID = ""
					ep.Nickname = ""
					pa.stopSessionContext()
					pa.DiceServing = false
					pa.markQrLoginFailed()
					ep.State = 3
					ep.Enable = false
					removeOfficialQQEndpoint(d.ImSession, ep)
					d.LastUpdatedTime = time.Now().Unix()
					d.Save(false)
					log.Infof("official qq 临时扫码端点已移除: UIN=%s temporaryID=%s", probe.UIN, ep.ID)
					return
				}

				pa.applyProbeResult(probe)
				d.LastUpdatedTime = time.Now().Unix()
				d.Save(false)
				log.Infof("official qq 扫码探测完成，UIN=%s，开始连接", probe.UIN)
				if pa.connect(probe) != 0 {
					ep.Enable = false
					d.LastUpdatedTime = time.Now().Unix()
					d.Save(false)
				}
				return

			case qqBotBindStatusExpired:
				newTaskID, newKey, cerr := qqBotCreateBindTask()
				if cerr != nil {
					curSession.mu.Unlock()
					pa.failQrLogin("official qq 刷新扫码任务失败: ", cerr)
					return
				}
				newQrURL := qqBotBuildConnectURL(newTaskID, curSession.Source)
				newQrCodeData, qerr := qrcode.Encode(newQrURL, qrcode.Medium, 256)
				if qerr != nil {
					curSession.mu.Unlock()
					pa.failQrLogin("official qq 生成新二维码失败: ", qerr)
					return
				}
				curSession.TaskID = newTaskID
				curSession.Key = newKey
				curSession.QrURL = newQrURL
				curSession.mu.Unlock()

				pa.qrMu.Lock()
				pa.QrURL = newQrURL
				pa.QrCodeData = newQrCodeData
				pa.QrLoginState = OfficialQQLoginStateQRWaitingForScan
				pa.qrMu.Unlock()
				log.Info("official qq 二维码已刷新")

			default:
				curSession.mu.Unlock()
			}
		}
	}()
}
