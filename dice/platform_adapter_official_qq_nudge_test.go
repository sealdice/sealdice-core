//nolint:testpackage // 需要直接验证官方 QQ 适配器的原始事件解析和异步回复绑定。
package dice

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sealdice/botgo/dto"
	botevent "github.com/sealdice/botgo/event"
	"github.com/sealdice/botgo/interaction/signature"

	"sealdice-core/dice/events"
	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

const (
	officialQQNudgeTestUIN       = "12345"
	officialQQNudgeTestGroup     = "GROUP_OPENID"
	officialQQNudgeTestMember    = "MEMBER_OPENID"
	officialQQNudgeTestMessageID = "ROBOT1.0_NUDGE_MESSAGE_ID"
	officialQQNudgeTestUser      = "USER_OPENID"
	officialQQNudgeTestBot       = "BOT_OPENID"
)

type officialQQPokeSend struct {
	groupID    string
	isPrivate  bool
	text       string
	messageID  string
	eventID    string
	playerID   string
	playerName string
	ctxPrivate bool
}

// officialQQPokeSpyAdapter 覆写群发送并在发送线程内读取上下文，
// 通过 channel 把快照交给测试线程，避免异步发送造成数据竞争。
type officialQQPokeSpyAdapter struct {
	*mockPlatformAdapter
	sends chan officialQQPokeSend
}

func (s *officialQQPokeSpyAdapter) SendToGroup(ctx *MsgContext, groupID, text, _ string) {
	s.capture(ctx, groupID, text, false)
}

func (s *officialQQPokeSpyAdapter) SendToPerson(ctx *MsgContext, userID, text, _ string) {
	s.capture(ctx, userID, text, true)
}

func (s *officialQQPokeSpyAdapter) capture(ctx *MsgContext, recipientID, text string, isPrivate bool) {
	messageID, _ := VarGetValueStr(ctx, "$tMsgID")
	eventID, _ := VarGetValueStr(ctx, "$tEventID")
	send := officialQQPokeSend{
		groupID:    recipientID,
		isPrivate:  isPrivate,
		text:       text,
		messageID:  messageID,
		eventID:    eventID,
		playerID:   ctx.Player.UserID,
		playerName: ctx.Player.Name,
		ctxPrivate: ctx.IsPrivate,
	}
	s.sends <- send
}

func newOfficialQQNudgeTestEnv(t *testing.T) (*Dice, *PlatformAdapterOfficialQQ, *officialQQPokeSpyAdapter) {
	t.Helper()
	d, ep, baseAdapter, _ := newExecuteNewTestDice(t)
	if err := d.DBOperator.GetDataDB(constant.WRITE).AutoMigrate(&model.AttributesItemModel{}); err != nil {
		t.Fatalf("AutoMigrate attrs: %v", err)
	}
	spy := &officialQQPokeSpyAdapter{
		mockPlatformAdapter: baseAdapter,
		sends:               make(chan officialQQPokeSend, 4),
	}
	ep.Platform = "QQ"
	ep.ProtocolType = "official"
	ep.UserID = formatDiceIDOfficialQQ(officialQQNudgeTestUIN)
	ep.Adapter = spy
	d.Config.QQEnablePoke = true
	d.Config.MessageDelayRangeStart = 0
	d.Config.MessageDelayRangeEnd = 0
	d.Config.OfficialQQUseNameCard = false
	d.Config.OfficialQQUseMarkdown = false

	pa := &PlatformAdapterOfficialQQ{
		UIN:      officialQQNudgeTestUIN,
		EndPoint: ep,
	}
	return d, pa, spy
}

func officialQQNudgeRawPayload(t *testing.T, wrapper string, nudge map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": "EVENT_ID",
		"t":  "GROUP_MESSAGE_CREATE",
		wrapper: map[string]any{
			"id":           officialQQNudgeTestMessageID,
			"group_openid": officialQQNudgeTestGroup,
			"message_type": officialQQMessageTypeNudge,
			"content":      ".r1d1",
			"nudge":        nudge,
		},
	})
	if err != nil {
		t.Fatalf("marshal nudge payload: %v", err)
	}
	return raw
}

func officialQQNudgeFixture() map[string]any {
	return map[string]any{
		"from": map[string]any{
			"id":              "ROBOT1.0_NUDGE_SENDER_ID",
			"member_openid":   officialQQNudgeTestMember,
			"member_nickname": "戳人的群友",
			"is_you":          false,
		},
		"to": map[string]any{
			"id":              "ROBOT1.0_NUDGE_TARGET_ID",
			"member_openid":   "BOT_MEMBER_OPENID",
			"member_nickname": "被戳的机器人",
			"is_you":          true,
		},
	}
}

func officialQQC2CNudgeRawPayload(t *testing.T, wrapper string, nudge map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": "EVENT_ID",
		"t":  "C2C_MESSAGE_CREATE",
		wrapper: map[string]any{
			"id":           officialQQNudgeTestMessageID,
			"message_type": officialQQMessageTypeNudge,
			"content":      ".r1d1",
			"nudge":        nudge,
		},
	})
	if err != nil {
		t.Fatalf("marshal C2C nudge payload: %v", err)
	}
	return raw
}

func officialQQC2CNudgeFixture() map[string]any {
	return map[string]any{
		"from": map[string]any{
			"id":           "ROBOT1.0_NUDGE_SENDER_ID",
			"username":     "小华",
			"user_openid":  officialQQNudgeTestUser,
			"union_openid": "USER_UNION_OPENID",
		},
		"to": map[string]any{
			"id":           officialQQNudgeTestBot,
			"username":     "机器人123",
			"user_openid":  officialQQNudgeTestBot,
			"union_openid": "BOT_UNION_OPENID",
		},
		"action": "戳一戳",
	}
}

func waitOfficialQQPokeSend(t *testing.T, spy *officialQQPokeSpyAdapter) officialQQPokeSend {
	t.Helper()
	select {
	case send := <-spy.sends:
		return send
	case <-time.After(5 * time.Second):
		t.Fatal("等待官方 QQ 戳一戳回复超时")
		return officialQQPokeSend{}
	}
}

func TestOfficialQQGroupNudgeRepliesWithPassiveMessage(t *testing.T) {
	_, pa, spy := newOfficialQQNudgeTestEnv(t)
	raw := officialQQNudgeRawPayload(t, "d", officialQQNudgeFixture())
	data := &dto.WSGroupMessageData{
		ID:          officialQQNudgeTestMessageID,
		GroupOpenID: officialQQNudgeTestGroup,
		MessageType: officialQQMessageTypeNudge,
		// 即使回执带有看起来像命令的内容，也必须按戳一戳处理，不能交给普通消息执行器。
		Content: ".r1d1",
	}

	if err := pa.GroupMessageReceive(&dto.WSPayload{RawMessage: raw}, data); err != nil {
		t.Fatalf("GroupMessageReceive returned error: %v", err)
	}
	send := waitOfficialQQPokeSend(t, spy)

	wantGroupID := formatDiceIDOfficialQQGroupOpenID(officialQQNudgeTestUIN, officialQQNudgeTestGroup)
	if send.isPrivate {
		t.Fatal("group poke reply used private send path")
	}
	if send.groupID != wantGroupID {
		t.Fatalf("reply group ID = %q, want %q", send.groupID, wantGroupID)
	}
	if send.text != "海豹核心咕踊了一下" {
		t.Fatalf("reply text = %q, want built-in poke template", send.text)
	}
	if send.messageID != officialQQNudgeTestMessageID {
		t.Fatalf("$tMsgID = %q, want %q", send.messageID, officialQQNudgeTestMessageID)
	}
	if send.eventID != "" {
		t.Fatalf("$tEventID = %q, want empty for passive message reply", send.eventID)
	}
	wantPlayerID := formatDiceIDOfficialQQMemberOpenID(officialQQNudgeTestUIN, officialQQNudgeTestGroup, officialQQNudgeTestMember)
	if send.playerID != wantPlayerID {
		t.Fatalf("poke player ID = %q, want %q", send.playerID, wantPlayerID)
	}
	if send.playerName != "戳人的群友" {
		t.Fatalf("poke player name = %q, want %q", send.playerName, "戳人的群友")
	}
	if send.ctxPrivate {
		t.Fatal("group poke context unexpectedly marked as private")
	}
	select {
	case extra := <-spy.sends:
		t.Fatalf("戳一戳回执被额外当作普通消息处理，收到第二条回复: %q", extra.text)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestOfficialQQC2CNudgeRepliesWithPassiveMessage(t *testing.T) {
	_, pa, spy := newOfficialQQNudgeTestEnv(t)
	raw := officialQQC2CNudgeRawPayload(t, "d", officialQQC2CNudgeFixture())
	data := &dto.WSC2CMessageData{
		ID:          officialQQNudgeTestMessageID,
		MessageType: officialQQMessageTypeNudge,
		// 单聊回执即使带有命令文本，也只能触发戳一戳文案，不能进入普通消息执行器。
		Content: ".r1d1",
	}

	if err := pa.C2CMessageReceiveFromEvent(&dto.WSPayload{RawMessage: raw}, data); err != nil {
		t.Fatalf("C2CMessageReceiveFromEvent returned error: %v", err)
	}
	send := waitOfficialQQPokeSend(t, spy)

	wantUserID := formatDiceIDOfficialQQUserOpenID(officialQQNudgeTestUIN, officialQQNudgeTestUser)
	if !send.isPrivate {
		t.Fatal("C2C poke reply did not use SendToPerson")
	}
	if send.groupID != wantUserID {
		t.Fatalf("reply user ID = %q, want %q", send.groupID, wantUserID)
	}
	if send.text != "海豹核心咕踊了一下" {
		t.Fatalf("reply text = %q, want built-in poke template", send.text)
	}
	if send.messageID != officialQQNudgeTestMessageID {
		t.Fatalf("$tMsgID = %q, want %q", send.messageID, officialQQNudgeTestMessageID)
	}
	if send.eventID != "" {
		t.Fatalf("$tEventID = %q, want empty for passive message reply", send.eventID)
	}
	if send.playerID != wantUserID {
		t.Fatalf("poke player ID = %q, want %q", send.playerID, wantUserID)
	}
	if send.playerName != "小华" {
		t.Fatalf("poke player name = %q, want %q", send.playerName, "小华")
	}
	if !send.ctxPrivate {
		t.Fatal("C2C poke context was not marked as private")
	}
	select {
	case extra := <-spy.sends:
		t.Fatalf("戳一戳回执被额外当作普通消息处理，收到第二条回复: %q", extra.text)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestParseOfficialQQGroupNudgeSupportsBothEnvelopes(t *testing.T) {
	for _, wrapper := range []string{"d", "data"} {
		t.Run(wrapper, func(t *testing.T) {
			raw := officialQQNudgeRawPayload(t, wrapper, officialQQNudgeFixture())
			nudge := parseOfficialQQGroupNudge(&dto.WSPayload{RawMessage: raw})
			if nudge == nil || nudge.From == nil || nudge.To == nil {
				t.Fatalf("parseOfficialQQGroupNudge(%s) = %#v, want parsed nudge", wrapper, nudge)
			}
			if nudge.From.MemberOpenID != officialQQNudgeTestMember || !nudge.To.IsYou || nudge.From.IsYou {
				t.Fatalf("parsed nudge = %#v", nudge)
			}
		})
	}
	if nudge := parseOfficialQQGroupNudge(nil); nudge != nil {
		t.Fatalf("nil event parsed as %#v", nudge)
	}
	if nudge := parseOfficialQQGroupNudge(&dto.WSPayload{RawMessage: []byte("{")}); nudge != nil {
		t.Fatalf("invalid JSON parsed as %#v", nudge)
	}
}

func TestParseOfficialQQC2CNudgeSupportsBothEnvelopes(t *testing.T) {
	for _, wrapper := range []string{"d", "data"} {
		t.Run(wrapper, func(t *testing.T) {
			raw := officialQQC2CNudgeRawPayload(t, wrapper, officialQQC2CNudgeFixture())
			nudge := parseOfficialQQC2CNudge(&dto.WSPayload{RawMessage: raw})
			if nudge == nil || nudge.From == nil || nudge.To == nil {
				t.Fatalf("parseOfficialQQC2CNudge(%s) = %#v, want parsed nudge", wrapper, nudge)
			}
			if nudge.From.UserOpenID != officialQQNudgeTestUser || nudge.From.Username != "小华" ||
				nudge.To.UserOpenID != officialQQNudgeTestBot || nudge.Action != "戳一戳" {
				t.Fatalf("parsed C2C nudge = %#v", nudge)
			}
		})
	}
	if nudge := parseOfficialQQC2CNudge(nil); nudge != nil {
		t.Fatalf("nil event parsed as %#v", nudge)
	}
	if nudge := parseOfficialQQC2CNudge(&dto.WSPayload{RawMessage: []byte("{")}); nudge != nil {
		t.Fatalf("invalid JSON parsed as %#v", nudge)
	}
}

func TestBuildOfficialQQGroupPokeFiltersAndFallbackIdentity(t *testing.T) {
	const botID = "OpenQQ:12345"
	pa := &PlatformAdapterOfficialQQ{
		UIN: "12345",
		EndPoint: &EndPointInfo{
			EndPointInfoBase: EndPointInfoBase{UserID: botID},
		},
	}
	data := &dto.WSGroupMessageData{
		ID:          officialQQNudgeTestMessageID,
		GroupOpenID: officialQQNudgeTestGroup,
		MessageType: officialQQMessageTypeNudge,
	}

	nudge := &officialQQGroupNudge{
		From: &officialQQNudgeUser{ID: "FALLBACK_SENDER_ID", IsYou: false},
		To:   &officialQQNudgeUser{IsYou: true},
	}
	msg, poke := pa.buildOfficialQQGroupPoke(data, nudge)
	if msg == nil || poke == nil {
		t.Fatal("valid pokes with id fallback should build a poke event")
	}
	wantGroupID := formatDiceIDOfficialQQGroupOpenID(pa.UIN, officialQQNudgeTestGroup)
	wantSenderID := formatDiceIDOfficialQQMemberOpenID(pa.UIN, officialQQNudgeTestGroup, "FALLBACK_SENDER_ID")
	if poke.GroupID != wantGroupID || poke.SenderID != wantSenderID || poke.TargetID != botID || poke.IsPrivate {
		t.Fatalf("poke event = %#v", poke)
	}
	if msg.GroupID != wantGroupID || msg.Sender.UserID != wantSenderID || msg.Sender.Nickname != "用户R_ID" {
		t.Fatalf("poke pseudo message = %#v", msg)
	}

	cases := map[string]func(*dto.WSGroupMessageData, *officialQQGroupNudge){
		"missing from":         func(_ *dto.WSGroupMessageData, n *officialQQGroupNudge) { n.From = nil },
		"missing to":           func(_ *dto.WSGroupMessageData, n *officialQQGroupNudge) { n.To = nil },
		"bot is sender":        func(_ *dto.WSGroupMessageData, n *officialQQGroupNudge) { n.From.IsYou = true },
		"bot is not recipient": func(_ *dto.WSGroupMessageData, n *officialQQGroupNudge) { n.To.IsYou = false },
		"no sender identity": func(_ *dto.WSGroupMessageData, n *officialQQGroupNudge) {
			n.From.ID = ""
			n.From.MemberOpenID = ""
		},
		"empty group open id": func(data *dto.WSGroupMessageData, _ *officialQQGroupNudge) { data.GroupOpenID = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			caseData := *data
			caseData.GroupOpenID = officialQQNudgeTestGroup
			caseNudge := &officialQQGroupNudge{
				From: &officialQQNudgeUser{ID: "SENDER_ID", IsYou: false},
				To:   &officialQQNudgeUser{IsYou: true},
			}
			mutate(&caseData, caseNudge)
			if msg, poke := pa.buildOfficialQQGroupPoke(&caseData, caseNudge); msg != nil || poke != nil {
				t.Fatalf("expected filtered poke for %s, got msg=%#v poke=%#v", name, msg, poke)
			}
		})
	}
}

func TestBuildOfficialQQC2CPokeFiltersAndFallbackIdentity(t *testing.T) {
	const botID = "OpenQQ:12345"
	pa := &PlatformAdapterOfficialQQ{
		UIN: "12345",
		EndPoint: &EndPointInfo{
			EndPointInfoBase: EndPointInfoBase{UserID: botID},
		},
	}
	data := &dto.WSC2CMessageData{
		ID:          officialQQNudgeTestMessageID,
		MessageType: officialQQMessageTypeNudge,
	}

	nudge := &officialQQC2CNudge{
		From: &officialQQNudgeUser{ID: "FALLBACK_SENDER_ID", Username: "小华"},
		To:   &officialQQNudgeUser{UserOpenID: officialQQNudgeTestBot},
	}
	msg, poke := pa.buildOfficialQQC2CPoke(data, nudge)
	if msg == nil || poke == nil {
		t.Fatal("valid C2C poke with id fallback should build a poke event")
	}
	wantSenderID := formatDiceIDOfficialQQUserOpenID(pa.UIN, "FALLBACK_SENDER_ID")
	if msg.MessageType != "private" || msg.GroupID != "" || msg.Sender.UserID != wantSenderID || msg.Sender.Nickname != "小华" {
		t.Fatalf("C2C poke pseudo message = %#v", msg)
	}
	if poke.GroupID != "" || poke.SenderID != wantSenderID || poke.TargetID != botID || !poke.IsPrivate {
		t.Fatalf("C2C poke event = %#v", poke)
	}

	cases := map[string]func(*dto.WSC2CMessageData, *officialQQC2CNudge){
		"missing from": func(_ *dto.WSC2CMessageData, n *officialQQC2CNudge) {
			n.From = nil
		},
		"missing to": func(_ *dto.WSC2CMessageData, n *officialQQC2CNudge) {
			n.To = nil
		},
		"no sender identity": func(_ *dto.WSC2CMessageData, n *officialQQC2CNudge) {
			n.From.ID = ""
			n.From.UserOpenID = ""
		},
		"no recipient identity": func(_ *dto.WSC2CMessageData, n *officialQQC2CNudge) {
			n.To.ID = ""
			n.To.UserOpenID = ""
		},
		"self poke": func(_ *dto.WSC2CMessageData, n *officialQQC2CNudge) {
			n.To.UserOpenID = n.From.UserOpenID
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			caseData := *data
			caseNudge := &officialQQC2CNudge{
				From: &officialQQNudgeUser{UserOpenID: officialQQNudgeTestUser, Username: "小华"},
				To:   &officialQQNudgeUser{UserOpenID: officialQQNudgeTestBot},
			}
			mutate(&caseData, caseNudge)
			if msg, poke := pa.buildOfficialQQC2CPoke(&caseData, caseNudge); msg != nil || poke != nil {
				t.Fatalf("expected filtered C2C poke for %s, got msg=%#v poke=%#v", name, msg, poke)
			}
		})
	}

	pa.botID = "BOT_SENDER_OPENID"
	botSenderNudge := &officialQQC2CNudge{
		From: &officialQQNudgeUser{UserOpenID: pa.botID},
		To:   &officialQQNudgeUser{UserOpenID: officialQQNudgeTestBot},
	}
	if msg, poke := pa.buildOfficialQQC2CPoke(data, botSenderNudge); msg != nil || poke != nil {
		t.Fatalf("expected filtered C2C poke from known bot, got msg=%#v poke=%#v", msg, poke)
	}
}

func TestOfficialQQGroupNudgeEnvelopeDataAlsoTriggersReply(t *testing.T) {
	_, pa, spy := newOfficialQQNudgeTestEnv(t)
	raw := officialQQNudgeRawPayload(t, "data", officialQQNudgeFixture())
	data := &dto.WSGroupMessageData{
		ID:          officialQQNudgeTestMessageID,
		GroupOpenID: officialQQNudgeTestGroup,
		MessageType: officialQQMessageTypeNudge,
	}
	if err := pa.GroupMessageReceive(&dto.WSPayload{RawMessage: raw}, data); err != nil {
		t.Fatalf("GroupMessageReceive returned error: %v", err)
	}
	send := waitOfficialQQPokeSend(t, spy)
	if !strings.Contains(send.text, "咕踊了一下") || send.messageID != officialQQNudgeTestMessageID {
		t.Fatalf("unexpected poke reply: %#v", send)
	}
}

func TestOfficialQQNudgeWaitsForOnPokeBeforeReturning(t *testing.T) {
	d, pa, spy := newOfficialQQNudgeTestEnv(t)
	onPokeStarted := make(chan struct{})
	releaseOnPoke := make(chan struct{})
	d.RegisterExtension(&ExtInfo{
		Name:            "test_nudge_wait",
		AutoActive:      true,
		ActiveOnPrivate: true,
		OnPoke: func(_ *MsgContext, _ *events.PokeEvent) {
			close(onPokeStarted)
			<-releaseOnPoke
		},
	})
	raw := officialQQC2CNudgeRawPayload(t, "d", officialQQC2CNudgeFixture())
	data := &dto.WSC2CMessageData{
		ID:          officialQQNudgeTestMessageID,
		MessageType: officialQQMessageTypeNudge,
	}

	done := make(chan error, 1)
	go func() {
		done <- pa.C2CMessageReceiveFromEvent(&dto.WSPayload{RawMessage: raw}, data)
	}()
	select {
	case <-onPokeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 OnPoke 回调超时")
	}
	select {
	case err := <-done:
		t.Fatalf("戳一戳处理尚未完成，事件处理器已提前返回: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseOnPoke)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("C2CMessageReceiveFromEvent returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待戳一戳事件处理器返回超时")
	}
	send := waitOfficialQQPokeSend(t, spy)
	if !send.ctxPrivate {
		t.Fatal("C2C poke context was not marked as private")
	}
}

func signedOfficialQQWebhookRequest(t *testing.T, body []byte, secret string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set(signature.HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
	sig, err := signature.Generate(secret, req.Header, body)
	if err != nil {
		t.Fatalf("generate webhook signature: %v", err)
	}
	req.Header.Set(signature.HeaderSig, sig)
	return req
}

func TestOfficialQQWebhookDeduplicatesNudgeRetry(t *testing.T) {
	_, pa, spy := newOfficialQQNudgeTestEnv(t)
	pa.AppID = t.Name() + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	pa.AppSecret = "secret"
	botevent.RegisterHandlersByAppID(pa.AppID, pa.makeHandlers()...)
	handler := newOfficialQQWebhookHandler(pa, nil)
	t.Cleanup(pa.webhookDeduper.Stop)
	body := officialQQNudgeRawPayload(t, "d", officialQQNudgeFixture())

	for i := range 2 {
		req := signedOfficialQQWebhookRequest(t, body, pa.AppSecret)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d: %s", i, rec.Code, rec.Body.String())
		}
		var ack struct {
			Op   dto.OPCode `json:"op"`
			Data int        `json:"d"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
			t.Fatalf("request %d decode ack: %v", i, err)
		}
		if ack.Op != dto.HTTPCallbackAck || ack.Data != 0 {
			t.Fatalf("request %d unexpected ack: %#v", i, ack)
		}
	}

	send := waitOfficialQQPokeSend(t, spy)
	if !strings.Contains(send.text, "咕踊了一下") {
		t.Fatalf("unexpected poke reply: %#v", send)
	}
	select {
	case extra := <-spy.sends:
		t.Fatalf("重复事件再次触发了戳一戳回复: %#v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}
