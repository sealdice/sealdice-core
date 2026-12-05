package dice

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sealdice-core/dice/service"
	"sealdice-core/message"
	"sealdice-core/model"
	"sealdice-core/utils"
)

// fwlog © 2026 茶叶 & 希亚 (Apache-2.0).
// 原作者：茶叶（Python 版 fwlog_bot.py）。插件移植：希亚（海豹 JS/TS 版）。
// provenance-mark: chaye-xia/fwlog-seed-f6d2a91c
const logFWHelp = `只录入当前群或私聊收到的合并转发消息。
.logfw new [名称] // 新建并开始录入，同名会覆盖原转发日志
.logfw on [名称] // 继续录入指定或当前转发日志
.logfw off // 暂停录入
.logfw end [名称] // 结束录入，发送日志链接和 TXT
.logfw del <名称> // 删除指定转发日志
.logfw clear // 删除本会话全部转发日志`

// Commands and imports share a turn order. Waiting for OneBot replies must leave
// the WebSocket receive loop free to dispatch those same replies.
type logFWQueue struct {
	mu   sync.Mutex
	last chan struct{}
}

func (q *logFWQueue) submit(d *Dice, task func()) {
	done := make(chan struct{})
	q.mu.Lock()
	prev := q.last
	q.last = done
	q.mu.Unlock()
	d.runMessageTask(func() {
		defer close(done)
		defer ErrorLogAndContinue(d)
		if prev != nil {
			<-prev
		}
		task()
	})
}

func newLogFWCommand() *CmdItemInfo {
	return &CmdItemInfo{
		Name: "logfw", ShortHelp: logFWHelp, Help: logFWHelp,
		Solve: func(ctx *MsgContext, msg *Message, args *CmdArgs) CmdExecuteResult {
			sub := strings.ToLower(args.GetArgN(1))
			name := args.GetRestArgsFrom(2)
			showHelp := CmdExecuteResult{Matched: true, Solved: true, ShowHelp: true}
			switch sub {
			case "new", "on", "end":
			case "off", "clear":
				if name != "" {
					return showHelp
				}
			case "del":
				if name == "" {
					return showHelp
				}
			default:
				return showHelp
			}
			ctx.Group.logFWQueue.submit(ctx.Dice, func() {
				reply, err := runLogFWCommand(ctx, msg, sub, name)
				if err != nil {
					reply = "合并转发日志操作失败：" + err.Error()
				}
				if reply != "" {
					ReplyToSenderRaw(ctx, msg, reply, "skip")
				}
			})
			return CmdExecuteResult{Matched: true, Solved: true}
		},
	}
}

func runLogFWCommand(ctx *MsgContext, msg *Message, sub, name string) (string, error) {
	op, groupID := ctx.Dice.DBOperator, ctx.Group.GroupID
	scope := service.ForwardLogGroup(groupID)
	switch sub {
	case "clear":
		return "已清除本会话的全部转发日志。", service.ClearForwardLogs(op, groupID)
	case "del":
		return fmt.Sprintf("已删除转发日志《%s》。", name), service.LogDelete(op, scope, name)
	case "new", "on":
		switch ctx.EndPoint.Adapter.(type) {
		case logFWRequester:
		case *PlatformAdapterOfficialQQ:
			if msg.Platform != "OpenQQ" {
				return "官 Bot 支持在 QQ 群聊和单聊中录入合并转发。", nil
			}
		default:
			return "当前连接无法读取合并转发，请使用 QQ 官方机器人、Milky 或 OneBot。", nil
		}
	}
	if sub == "new" && name == "" {
		name = time.Now().Format("log-20060102-150405")
	}
	if name == "" {
		current, on, err := service.CurrentForwardLog(op, groupID)
		if err != nil {
			return "", err
		}
		if current == nil {
			return "当前没有选中的转发日志，请先使用 .logfw new [名称]。", nil
		}
		if sub == "off" {
			if !on {
				return "当前转发日志已暂停录入。", nil
			}
			return fmt.Sprintf("已暂停录入《%s》。", current.Name), service.PauseForwardLog(op, current.ID)
		}
		name = current.Name
	}
	if sub == "new" || sub == "on" {
		return fmt.Sprintf("开始录入《%s》，请发送合并转发消息。", name), service.StartForwardLog(op, groupID, name, sub == "new")
	}
	log, err := service.LogGetByGroupIDAndName(op, scope, name)
	if err != nil {
		return "", err
	}
	if err := service.PauseForwardLog(op, log.ID); err != nil {
		return "", err
	}
	if log.Size == nil || *log.Size == 0 {
		return fmt.Sprintf("《%s》已结束录入，日志为空。", name), nil
	}
	return exportLogFW(ctx, msg, log)
}

func receiveLogFW(ep *EndPointInfo, msg *Message, id string, read func() ([]model.LogOneItem, error)) {
	if id == "" || msg.Sender.UserID == ep.UserID {
		return
	}
	groupID := msg.GroupID
	if msg.MessageType == "private" {
		groupID = "PG-" + msg.Sender.UserID
	}
	group, ok := ep.Session.ServiceAtNew.Load(groupID)
	if !ok || group.ExtGetActive("log") == nil {
		return
	}
	ctx := &MsgContext{
		Dice: ep.Session.Parent, Session: ep.Session, EndPoint: ep, Group: group,
		MessageType: msg.MessageType, IsPrivate: msg.MessageType == "private",
		Player: &GroupPlayerInfo{UserID: msg.Sender.UserID, Name: msg.Sender.Nickname},
	}
	if !group.IsActive(ctx) {
		return
	}
	group.logFWQueue.submit(ctx.Dice, func() {
		log, on, err := service.CurrentForwardLog(ctx.Dice.DBOperator, groupID)
		if err != nil {
			ctx.Dice.Logger.Errorf("读取转发日志状态失败: %v", err)
			return
		}
		if !on {
			return
		}
		if ctx.fillPrivilege(msg) == -30 {
			return
		}
		items, err := read()
		if err == nil && len(items) == 0 {
			err = errors.New("转发中没有可录入的消息")
		}
		if err == nil {
			err = service.AppendForwardLog(ctx.Dice.DBOperator, log, id, items)
		}
		if err != nil {
			ctx.Dice.Logger.Warnf("录入合并转发失败: group=%s log=%s err=%v", groupID, log.Name, err)
			VarSetValueStr(ctx, "$tMsgID", fmt.Sprint(msg.RawID))
			ReplyToSenderRaw(ctx, msg, "合并转发未录入《"+log.Name+"》，请重新发送该转发消息。", "skip")
		}
	})
}

func exportLogFW(ctx *MsgContext, msg *Message, log *model.LogInfo) (string, error) {
	path, _, err := GetLogTxt(ctx, log.GroupID, log.Name, log.Name)
	if err != nil {
		return "", errors.New(logExportErrorReply(err))
	}
	_, link, uploadErr := LogSendToBackendByInfo(ctx, log, false)
	reply := fmt.Sprintf("《%s》已结束录入，共 %d 条。", log.Name, *log.Size)
	if uploadErr != nil {
		ctx.Dice.Logger.Warnf("转发日志上传失败: %v", uploadErr)
		reply += "\n日志站上传失败，可用 .logfw end 重试。"
	} else {
		reply += "\n" + link
	}
	ReplyToSenderRaw(ctx, msg, reply, "skip")
	if _, ok := ctx.EndPoint.Adapter.(*PlatformAdapterOfficialQQ); ok {
		SendFileToSenderRaw(ctx, msg, logExportFileURI(path), "skip")
		return "", nil
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New(logExportErrorReply(err))
	}
	file := "base64://" + base64.StdEncoding.EncodeToString(body)
	err = sendLogFWFile(ctx.EndPoint.Adapter, msg, filepath.Base(path), file)
	if err != nil {
		// Use literal text segments so that CQ codes inside an archive stay text.
		ReplyToSenderRaw(ctx, msg, "TXT 文件发送失败，以下按顺序发送日志正文。", "skip")
		for _, part := range utils.SplitLongText(string(body), 2000, "") {
			if legacy, ok := ctx.EndPoint.Adapter.(*PlatformAdapterGocq); ok {
				escaped := strings.NewReplacer("&", "&amp;", "[", "&#91;", "]", "&#93;").Replace(part)
				if ctx.IsPrivate {
					legacy.SendToPerson(ctx, msg.Sender.UserID, escaped, "skip")
				} else {
					legacy.SendToGroup(ctx, msg.GroupID, escaped, "skip")
				}
				continue
			}
			segments := []message.IMessageElement{&message.TextElement{Content: part}}
			if ctx.IsPrivate {
				ctx.EndPoint.Adapter.SendSegmentToPerson(ctx, msg.Sender.UserID, segments, "skip")
			} else {
				ctx.EndPoint.Adapter.SendSegmentToGroup(ctx, msg.GroupID, segments, "skip")
			}
		}
	}
	return "", nil
}
