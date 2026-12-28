//nolint:testpackage // 需要直接验证官方 QQ 适配器的原始事件解析和异步回复绑定。
package dice

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sealdice/botgo/dto"

	"sealdice-core/model"
	"sealdice-core/utils/constant"
)

const (
	officialQQNudgeTestUIN       = "12345"
	officialQQNudgeTestGroup     = "GROUP_OPENID"
	officialQQNudgeTestMember    = "MEMBER_OPENID"
	officialQQNudgeTestMessageID = "ROBOT1.0_NUDGE_MESSAGE_ID"
)

type officialQQPokeSend struct {
	groupID    string
	text       string
	messageID  string
	eventID    string
	playerID   string
	playerName string
}

// officialQQPokeSpyAdapter 覆写群发送并在发送线程内读取上下文，
// 通过 channel 把快照交给测试线程，避免异步发送造成数据竞争。
type officialQQPokeSpyAdapter struct {
	*mockPlatformAdapter
	sends chan officialQQPokeSend
}

func (s *officialQQPokeSpyAdapter) SendToGroup(ctx *MsgContext, groupID, text, _ string) {
	messageID, _ := VarGetValueStr(ctx, "$tMsgID")
	eventID, _ := VarGetValueStr(ctx, "$tEventID")
	send := officialQQPokeSend{
		groupID:    groupID,
		text:       text,
		messageID:  messageID,
		eventID:    eventID,
		playerID:   ctx.Player.UserID,
		playerName: ctx.Player.Name,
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
