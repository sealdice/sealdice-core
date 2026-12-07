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

func (q *logFWQueue) inOrder(task func()) func() {
	done := make(chan struct{})
	q.mu.Lock()
	prev := q.last
	q.last = done
	q.mu.Unlock()
	return func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		task()
	}
}

func (q *logFWQueue) submit(d *Dice, task func()) {
	d.runMessageTask(q.inOrder(func() {
		defer ErrorLogAndContinue(d)
		task()
	}))
}

// Claim the command's place before an asynchronous command handler can be overtaken
// by the next incoming forward. Permission checks and command overrides run as usual.
func (ctx *MsgContext) runCommandTask(args *CmdArgs, runInSync bool, task func()) {
	if args.Command == "logfw" && ctx.Group != nil {
		ctx.logFWCommandQueued = true
		ctx.Group.logFWQueue.submit(ctx.Dice, task)
	} else if runInSync {
		task()
	} else {
		ctx.Dice.runMessageTask(task)
	}
}

func newLogFWCommand() *CmdItemInfo {
	return &CmdItemInfo{
		Name: "logfw", ShortHelp: logFWHelp, Help: logFWHelp,
		Solve: func(ctx *MsgContext, msg *Message, args *CmdArgs) CmdExecuteResult {
			sub := strings.ToLower(args.GetArgN(1))
			name := args.GetRestArgsFrom(2)
			showHelp := CmdExecuteResult{Matched: true, Solved: true, ShowHelp: true}
			valid := false
			switch sub {
			case "new", "on", "end":
				valid = true
			case "off", "clear":
				valid = name == ""
			case "del":
				valid = name != ""
			}
			if !valid {
				return showHelp
			}

			run := func() {
				reply, err := runLogFWCommand(ctx, msg, sub, name)
				if err != nil {
					reply = "合并转发日志操作失败：" + err.Error()
				}
				if reply != "" {
					ReplyToSenderRaw(ctx, msg, reply, "skip")
				}
			}
			if ctx.logFWCommandQueued {
				run()
			} else {
				// An alias or an extension may invoke Solve outside normal dispatch.
				ctx.Group.logFWQueue.submit(ctx.Dice, run)
			}
			return CmdExecuteResult{Matched: true, Solved: true}
		},
	}
}

type forwardLogState struct {
	ID uint64 `json:"id"`
	On bool   `json:"on"`
}

// A nil group field predates the selection (or has never used logfw). A saved
// zero ID means no selection and must not restore an old marker after a restart.
func (ctx *MsgContext) getForwardLogState() (forwardLogState, error) {
	if state := ctx.Group.forwardLog.Load(); state != nil {
		return *state, nil
	}
	id, on, err := service.LegacyForwardLogSelection(ctx.Dice.DBOperator, ctx.Group.GroupID)
	if err != nil {
		return forwardLogState{}, err
	}
	return ctx.setForwardLog(id, on), nil
}

func (ctx *MsgContext) setForwardLog(id uint64, on bool) forwardLogState {
	state := forwardLogState{ID: id, On: on}
	ctx.Group.forwardLog.Store(&state)
	ctx.Group.MarkDirty(ctx.Dice)
	return state
}

// A saved selection can outlive the archive if it was deleted through the log API.
func (ctx *MsgContext) selectedForwardLog(state forwardLogState) (*model.LogInfo, error) {
	if state.ID == 0 {
		return nil, service.ErrLogNotFound
	}
	log, err := service.LogGetByID(ctx.Dice.DBOperator, state.ID)
	if errors.Is(err, service.ErrLogNotFound) || (err == nil && log.GroupID != service.ForwardLogGroup(ctx.Group.GroupID)) {
		ctx.setForwardLog(0, false)
		return nil, service.ErrLogNotFound
	}
	return log, err
}

func runLogFWCommand(ctx *MsgContext, msg *Message, sub, name string) (string, error) {
	op, groupID := ctx.Dice.DBOperator, ctx.Group.GroupID
	scope := service.ForwardLogGroup(groupID)
	switch sub {
	case "clear":
		if err := service.ClearForwardLogs(op, groupID); err != nil {
			return "", err
		}
		ctx.setForwardLog(0, false)
		return "已清除本会话的全部转发日志。", nil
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
	if sub == "new" {
		if name == "" {
			name = time.Now().Format("log-20060102-150405-") + utils.NewID()
		}
		id, err := service.ResetForwardLog(op, groupID, name)
		if err != nil {
			return "", err
		}
		ctx.setForwardLog(id, true)
		return fmt.Sprintf("开始录入《%s》，请发送合并转发消息。", name), nil
	}
	state, err := ctx.getForwardLogState()
	if err != nil {
		return "", err
	}
	var log *model.LogInfo
	if name == "" {
		log, err = ctx.selectedForwardLog(state)
		if errors.Is(err, service.ErrLogNotFound) {
			return "当前没有选中的转发日志，请先使用 .logfw new [名称]。", nil
		}
	} else {
		log, err = service.LogGetByGroupIDAndName(op, scope, name)
	}
	if err != nil {
		return "", err
	}
	switch sub {
	case "on":
		ctx.setForwardLog(log.ID, true)
		return fmt.Sprintf("开始录入《%s》，请发送合并转发消息。", log.Name), nil
	case "del":
		if err := service.LogDeleteByID(op, log.ID); err != nil {
			return "", err
		}
		if state.ID == log.ID {
			ctx.setForwardLog(0, false)
		}
		return fmt.Sprintf("已删除转发日志《%s》。", log.Name), nil
	case "off":
		if !state.On {
			return "当前转发日志已暂停录入。", nil
		}
		ctx.setForwardLog(log.ID, false)
		return fmt.Sprintf("已暂停录入《%s》。", log.Name), nil
	}
	if state.ID == log.ID && state.On {
		ctx.setForwardLog(log.ID, false)
	}
	if log.Size == nil || *log.Size == 0 {
		return fmt.Sprintf("《%s》已结束录入，日志为空。", log.Name), nil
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
		state, err := ctx.getForwardLogState()
		if err != nil {
			ctx.Dice.Logger.Errorf("读取转发日志状态失败: %v", err)
			return
		}
		if !state.On {
			return
		}
		if ctx.fillPrivilege(msg) == -30 {
			return
		}
		log, err := ctx.selectedForwardLog(state)
		if errors.Is(err, service.ErrLogNotFound) {
			return
		}
		if err != nil {
			ctx.Dice.Logger.Errorf("读取转发日志失败: %v", err)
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
