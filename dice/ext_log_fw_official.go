package dice

import (
	"cmp"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/sealdice/botgo/dto"
	"github.com/tidwall/gjson"

	"sealdice-core/message"
	"sealdice-core/model"
)

func (pa *PlatformAdapterOfficialQQ) receiveOfficialLogFW(event *dto.WSPayload, msg *Message) {
	if event == nil {
		return
	}
	data := logFWField(gjson.ParseBytes(event.RawMessage), "d", "data")
	kind := data.Get("message_type").Int()
	if kind != 102 && kind != 101 && kind != 103 {
		return
	}
	// Only an explicit chat record or QQ's rendered record inside a quote is eligible.
	// A plain quote also has msg_elements, as does a parallel text/image message.
	var records []gjson.Result
	var collect func(gjson.Result, bool)
	collect = func(node gjson.Result, quoted bool) {
		kind := node.Get("message_type").Int()
		content := node.Get("content").String()
		renderedQuote := quoted && kind == 0 && officialFWHeader.MatchString(content) &&
			(strings.Contains(content, "[消息内容]") || strings.Contains(content, "[附件1]"))
		if kind == 102 || renderedQuote {
			records = append(records, node)
			return
		}
		if kind == 101 || kind == 103 {
			for _, child := range node.Get("msg_elements").Array() {
				collect(child, kind == 103)
			}
		}
	}
	collect(data, false)
	if len(records) == 0 {
		return
	}
	id := data.Get("id").String()
	for _, ext := range data.Get("message_scene.ext").Array() {
		if idx, ok := strings.CutPrefix(ext.String(), "msg_idx="); ok && idx != "" {
			id = idx
			break
		}
	}
	receiveLogFW(pa.EndPoint, msg, id, func() ([]model.LogOneItem, error) {
		var items []model.LogOneItem
		for _, record := range records {
			items = append(items, officialLogFWItems(record, msg.Time)...)
		}
		return items, nil
	})
}

func officialLogFWItems(record gjson.Result, received int64) []model.LogOneItem {
	if flat := parseOfficialLogFWText(record.Get("content").String(), received); len(flat) > 0 {
		return flat
	}
	var items []model.LogOneItem
	for _, node := range record.Get("msg_elements").Array() {
		content := node.Get("content").String()
		if flat := parseOfficialLogFWText(content, received); len(flat) > 0 {
			items = append(items, flat...)
			continue
		}
		if node.Get("message_type").Int() == 102 || (content == "" && node.Get("msg_elements").IsArray()) {
			items = append(items, officialLogFWItems(node, received)...)
			continue
		}
		part := &Message{Message: content}
		if raw := node.Get("attachments"); raw.IsArray() {
			for _, entry := range raw.Array() {
				var attachment dto.MessageAttachment
				if json.Unmarshal([]byte(entry.Raw), &attachment) == nil {
					appendAttachmentsToMessage(part, []*dto.MessageAttachment{&attachment})
				}
			}
		}
		if part.Message == "" {
			part.Message = node.Get("ark_data.prompt").String()
		}
		if strings.TrimSpace(part.Message) == "" {
			continue
		}
		uid := logFWField(node, "author.member_openid", "author.user_openid", "author.id").String()
		name := cmp.Or(node.Get("author.username").String(), uid, "未知发言人")
		ts := received
		stamp := node.Get("timestamp")
		if t, err := time.Parse(time.RFC3339, stamp.String()); err == nil {
			ts = t.Unix()
		} else if stamp.Type == gjson.Number && stamp.Int() > 0 {
			ts = stamp.Int()
		}
		items = append(items, model.LogOneItem{Nickname: name, IMUserID: uid, Time: ts, Message: part.Message})
	}
	return items
}

var (
	officialFWHeader = regexp.MustCompile(`(?m)^===[ \t]*消息[ \t]*[0-9]+[ \t]*===[ \t]*\r?$`)
	officialFWSubrow = regexp.MustCompile(`(?m)^---[ \t]*第[ \t]*[0-9]+[ \t]*条[ \t]*---[ \t]*\r?$`)
)

// QQ can render the whole archive into one content string, even in a C2C event.
func parseOfficialLogFWText(text string, received int64) []model.LogOneItem {
	blocks := officialFWHeader.Split(text, -1)
	if len(blocks) < 2 {
		return nil
	}
	blocks = blocks[1:]
	indent := ""
	if len(blocks) == 1 && strings.Contains(blocks[0], "聊天记录]") && strings.Contains(blocks[0], "[关联消息]") {
		if rows := officialFWSubrow.Split(blocks[0], -1); len(rows) > 1 {
			blocks, indent = rows[1:], "    "
		}
	}
	var items []model.LogOneItem
	for _, block := range blocks {
		var lines []string
		name := "未知发言人"
		inBody := false
		for line := range strings.SplitSeq(block, "\n") {
			line = strings.TrimPrefix(strings.TrimSuffix(line, "\r"), indent)
			switch {
			case strings.HasPrefix(line, "[消息内容]"):
				lines = append(lines, strings.TrimPrefix(strings.TrimPrefix(line, "[消息内容]"), " "))
				inBody = true
			case strings.HasPrefix(line, "[发送者]"):
				name = cmp.Or(strings.TrimSpace(strings.TrimPrefix(line, "[发送者]")), name)
				inBody = false
			case strings.HasPrefix(line, "[附件"):
				if _, ref, ok := strings.Cut(line, " URL:"); ok && strings.Contains(line, "类型:图片") {
					lines = append(lines, "[CQ:image,file="+message.EscapeCQParam(strings.TrimSpace(ref))+"]")
				} else {
					lines = append(lines, line)
				}
				inBody = false
			case strings.HasPrefix(line, "[消息类型]"), line == "[关联消息]":
				inBody = false
			case inBody:
				lines = append(lines, line)
			}
		}
		if body := strings.TrimRight(strings.Join(lines, "\n"), "\n"); body != "" {
			items = append(items, model.LogOneItem{Nickname: name, Time: received, Message: body})
		}
	}
	return items
}
