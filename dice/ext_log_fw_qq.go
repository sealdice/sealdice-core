package dice

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	milky "github.com/Szzrain/Milky-go-sdk"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"sealdice-core/message"
	"sealdice-core/model"
)

type logFWRequester interface {
	requestLogFW(action string, params map[string]any) ([]byte, error)
}

func (pa *PlatformAdapterMilky) requestLogFW(action string, params map[string]any) ([]byte, error) {
	pa.lifecycleMu.Lock()
	session, parent := pa.IntentSession, pa.sessionContext
	pa.lifecycleMu.Unlock()
	if session == nil || parent == nil {
		return nil, errors.New("当前 Milky 连接不可用")
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	return session.Request(http.MethodPost, action, params, milky.WithContext(ctx))
}

func (p *PlatformAdapterOnebot) requestLogFW(action string, params map[string]any) ([]byte, error) {
	if p.sendEmitter == nil || p.ctx == nil {
		return nil, errors.New("OneBot 连接不可用")
	}
	return p.sendEmitter.Raw(p.ctx, action, params)
}

func (pa *PlatformAdapterGocq) requestLogFW(action string, params map[string]any) ([]byte, error) {
	echo := "logfw-" + uuid.NewString()
	data, err := json.Marshal(oneBotCommand{Action: action, Params: params, Echo: echo})
	if err != nil {
		return nil, err
	}
	ch := make(chan []byte, 1)
	pa.logFWReplies.Store(echo, ch)
	defer pa.logFWReplies.Delete(echo)
	socketSendText(pa.Socket, string(data))
	select {
	case response := <-ch:
		return response, nil
	case <-time.After(15 * time.Second):
		return nil, context.DeadlineExceeded
	}
}

var errLogFWProtocol = errors.New("协议端未返回成功状态")

func callLogFW(p logFWRequester, action string, params map[string]any) (gjson.Result, error) {
	raw, err := p.requestLogFW(action, params)
	if err != nil {
		return gjson.Result{}, err
	}
	response := gjson.ParseBytes(raw)
	if response.Get("status").String() != "ok" || response.Get("retcode").Int() != 0 {
		return gjson.Result{}, fmt.Errorf("%w: %s (retcode=%s)", errLogFWProtocol, action, response.Get("retcode").String())
	}
	return response.Get("data"), nil
}

func receiveLogFWID(ep *EndPointInfo, msg *Message, p logFWRequester, id string) {
	receiveLogFW(ep, msg, id, func() ([]model.LogOneItem, error) {
		var data gjson.Result
		var err error
		if _, ok := p.(*PlatformAdapterMilky); ok {
			// The SDK's GetForwardedMessages decodes ordinary received messages.
			// A forwarded node has sender_name and segments, without a message_scene.
			data, err = callLogFW(p, milky.EndpointGetForwardedMessages, map[string]any{"forward_id": id})
		} else {
			data, err = callLogFW(p, "get_forward_msg", map[string]any{"id": id})
			if errors.Is(err, errLogFWProtocol) {
				data, err = callLogFW(p, "get_forward_msg", map[string]any{"message_id": id})
			}
		}
		if err != nil {
			return nil, err
		}
		return parseLogFWNodes(data, msg.Time), nil
	})
}

var logFWCQ = regexp.MustCompile(`\[CQ:forward,[^\]]+\]`)

func receiveOneBotLogFW(ep *EndPointInfo, msg *Message, p logFWRequester, body gjson.Result) {
	if body.Type == gjson.String {
		for _, cq := range logFWCQ.FindAllString(body.String(), -1) {
			args := CQParse(cq).Args
			id := cmp.Or(args["id"], args["res_id"], args["forward_id"], args["message_id"])
			receiveLogFWID(ep, msg, p, message.UnescapeCQParam(id))
		}
		return
	}
	for _, seg := range body.Array() {
		if seg.Get("type").String() == "forward" {
			id := logFWField(seg.Get("data"), "id", "res_id", "forward_id", "message_id").String()
			receiveLogFWID(ep, msg, p, id)
		}
	}
}

func logFWField(value gjson.Result, fields ...string) gjson.Result {
	for _, field := range fields {
		if v := value.Get(field); v.String() != "" {
			return v
		}
	}
	return gjson.Result{}
}

func parseLogFWNodes(data gjson.Result, fallbackTime int64) []model.LogOneItem {
	nodes := data
	if !nodes.IsArray() {
		nodes = logFWField(data, "messages", "message", "nodes")
	}
	var items []model.LogOneItem
	for _, node := range nodes.Array() {
		if node.Get("type").String() == "node" {
			node = node.Get("data")
		}
		body := logFWField(node, "segments", "message", "content")
		if !body.Exists() {
			continue
		}
		name := logFWField(node, "sender_name", "sender.card", "sender.nickname", "nickname", "name").String()
		uid := logFWField(node, "sender.user_id", "sender_uin", "user_id", "uin", "sender_qq", "qq", "sender_account", "sender_id").String()
		if uid == "" {
			// Some Milky implementations expose the QQ number only in the avatar URL.
			if avatar, err := url.Parse(node.Get("avatar_url").String()); err == nil && strings.HasSuffix(avatar.Hostname(), ".qlogo.cn") {
				n := cmp.Or(avatar.Query().Get("nk"), avatar.Query().Get("dst_uin"))
				if id, err := strconv.ParseUint(n, 10, 64); err == nil && id > 0 {
					uid = n
				}
			}
		}
		item := model.LogOneItem{Nickname: cmp.Or(name, uid, "未知发言人"), IMUserID: uid,
			Time: cmp.Or(node.Get("time").Int(), fallbackTime), Message: logFWBody(body)}
		if uid != "" {
			item.UniformID = FormatDiceIDQQ(uid)
		}
		items = append(items, item)
	}
	return items
}

func logFWBody(body gjson.Result) string {
	if !body.IsArray() {
		return body.String()
	}
	var text strings.Builder
	for _, seg := range body.Array() {
		kind, data := seg.Get("type").String(), seg.Get("data")
		switch kind {
		case "text":
			text.WriteString(data.Get("text").String())
		case "at", "mention":
			fmt.Fprintf(&text, "[CQ:at,qq=%s]", logFWField(data, "qq", "user_id").String())
		case "mention_all":
			text.WriteString("[CQ:at,qq=all]")
		case "image":
			ref := logFWField(data, "temp_url", "url", "file_url", "file").String()
			if ref == "" {
				text.WriteString("[图片]")
			} else {
				fmt.Fprintf(&text, "[CQ:image,file=%s]", message.EscapeCQParam(ref))
			}
		case "face":
			fmt.Fprintf(&text, "[CQ:face,id=%s]", logFWField(data, "face_id", "id").String())
		case "forward":
			text.WriteString("[嵌套转发]")
		default:
			fmt.Fprintf(&text, "[%s]", kind)
		}
	}
	return text.String()
}

func sendLogFWFile(adapter PlatformAdapter, msg *Message, name, file string) error {
	p, ok := adapter.(logFWRequester)
	if !ok {
		return errors.New("当前连接不支持发送转发日志文件")
	}
	params := map[string]any{"name": name, "file": file}
	_, isMilky := p.(*PlatformAdapterMilky)
	if isMilky {
		params = map[string]any{"file_name": name, "file_uri": file}
	}
	action := "upload_private_file"
	if msg.MessageType == "group" {
		action = "upload_group_file"
		params["group_id"] = ExtractQQEmitterGroupID(msg.GroupID)
		if isMilky {
			params["parent_folder_id"] = "/"
		}
	} else {
		params["user_id"] = ExtractQQEmitterUserID(msg.Sender.UserID)
	}
	_, err := callLogFW(p, action, params)
	return err
}
