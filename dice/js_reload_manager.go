package dice

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type JsReloadState string

type JsReloadRecoverMode string

type JsReloadScriptSnapshot struct {
	ExecID      string `json:"execId"`
	Name        string `json:"name"`
	Author      string `json:"author"`
	Filename    string `json:"filename"`
	DisplayFile string `json:"displayFile"`
	StartedAt   int64  `json:"startedAt"`
	ElapsedMs   int64  `json:"elapsedMs"`
}

type JsSkippedScriptInfo struct {
	Name     string `json:"name"`
	Author   string `json:"author"`
	Filename string `json:"filename"`
	Reason   string `json:"reason"`
}

type JsReloadSnapshot struct {
	State                JsReloadState           `json:"state"`
	OpID                 string                  `json:"opId"`
	Trigger              string                  `json:"trigger"`
	LoopVersion          int64                   `json:"loopVersion"`
	StartedAt            int64                   `json:"startedAt"`
	FinishedAt           int64                   `json:"finishedAt"`
	ElapsedMs            int64                   `json:"elapsedMs"`
	TotalScripts         int                     `json:"totalScripts"`
	LoadedScripts        int                     `json:"loadedScripts"`
	CurrentIndex         int                     `json:"currentIndex"`
	CurrentScript        *JsReloadScriptSnapshot `json:"currentScript,omitempty"`
	InterruptedScript    *JsReloadScriptSnapshot `json:"interruptedScript,omitempty"`
	InterruptRequested   bool                    `json:"interruptRequested"`
	InterruptRequestedAt int64                   `json:"interruptRequestedAt"`
	RuntimeActive        bool                    `json:"runtimeActive"`
	KeepStopped          bool                    `json:"keepStopped"`
	SkippedScripts       []JsSkippedScriptInfo   `json:"skippedScripts"`
	Message              string                  `json:"message"`
	Error                string                  `json:"error,omitempty"`
}

type JsReloadOptions struct {
	Trigger     string
	NonBlocking bool
	SkipScripts []string
}

type JsReloadResult struct {
	OpID              string
	State             JsReloadState
	Interrupted       bool
	InterruptedScript *JsReloadScriptSnapshot
	SkippedScripts    []JsSkippedScriptInfo
	Message           string
	Error             string
}

type JsInterruptRequest struct {
	OpID        string
	ExecID      string
	LoopVersion int64
}

type jsReloadInterruptToken struct {
	opID        string
	execID      string
	loopVersion int64
}

type activeJsScriptExec struct {
	opID        string
	execID      string
	loopVersion int64
	startedAt   time.Time
	script      JsReloadScriptSnapshot
	token       *jsReloadInterruptToken
	interruptFn func(any)
	interrupted bool
}

type jsScriptExecOutcome struct {
	err            error
	panicVal       any
	token          *jsReloadInterruptToken
	wasInterrupted bool
	envClosed      bool
	scriptSnap     *JsReloadScriptSnapshot
}

// JsReloadManager 统一管理 JS 扩展加载/重载生命周期与主动中断状态。
// 该管理器不依赖具体的 JSVM 类型，通过注入的中断回调解耦底层引擎。
type JsReloadManager struct {
	mu                   sync.Mutex
	opSeq                uint64
	execSeq              uint64
	state                JsReloadState
	opID                 string
	trigger              string
	loopVersion          int64
	startedAt            time.Time
	finishedAt           time.Time
	totalScripts         int
	loadedScripts        int
	currentIndex         int
	activeExec           *activeJsScriptExec
	loopInterruptFn      func(any)
	interruptedScript    *JsReloadScriptSnapshot
	interruptRequested   bool
	interruptRequestedAt time.Time
	runtimeActive        bool
	keepStopped          bool
	skippedScripts       []JsSkippedScriptInfo
	message              string
	errText              string
}

const (
	JsReloadStateIdle         JsReloadState = "idle"
	JsReloadStatePreparing    JsReloadState = "preparing"
	JsReloadStateLoading      JsReloadState = "loading"
	JsReloadStateInterrupting JsReloadState = "interrupting"
	JsReloadStateInterrupted  JsReloadState = "interrupted"
	JsReloadStateCompleted    JsReloadState = "completed"
	JsReloadStateFailed       JsReloadState = "failed"

	JsReloadRecoverModeReloadAll   JsReloadRecoverMode = "reload_all"
	JsReloadRecoverModeSkipScript  JsReloadRecoverMode = "skip_script"
	JsReloadRecoverModeKeepStopped JsReloadRecoverMode = "keep_stopped"
)

var (
	ErrJsReloadInProgress          = errors.New("正在重载中，请稍后再试")
	ErrJsReloadNotActive           = errors.New("当前没有正在执行的 JS 重载任务")
	ErrJsReloadInterruptMismatch   = errors.New("目标脚本执行已结束或状态已变化，未中断当前脚本")
	ErrJsReloadInvalidRecoverMode  = errors.New("不支持的恢复模式")
	ErrJsReloadMissingSkipTarget   = errors.New("未指定要跳过的脚本")
	ErrJsReloadInvalidInterruptReq = errors.New("缺少必要的重载操作标识")
	ErrJsReloadNotInterrupted      = errors.New("当前不处于已中断状态，无法保持停止")
)

func NewJsReloadManager() *JsReloadManager {
	return &JsReloadManager{
		state:          JsReloadStateIdle,
		skippedScripts: []JsSkippedScriptInfo{},
	}
}

func (m *JsReloadManager) BeginOperation(trigger string) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.opSeq++
	if trigger == "" {
		trigger = "internal"
	}
	m.opID = fmt.Sprintf("js-reload-%d", m.opSeq)
	m.trigger = trigger
	m.state = JsReloadStatePreparing
	m.loopVersion = 0
	m.startedAt = time.Now()
	m.finishedAt = time.Time{}
	m.totalScripts = 0
	m.loadedScripts = 0
	m.currentIndex = 0
	m.activeExec = nil
	m.loopInterruptFn = nil
	m.interruptedScript = nil
	m.interruptRequested = false
	m.interruptRequestedAt = time.Time{}
	m.keepStopped = false
	m.skippedScripts = []JsSkippedScriptInfo{}
	m.message = "正在准备重载 JS 扩展"
	m.errText = ""
	return m.opID
}

func (m *JsReloadManager) SetLoopVersion(opID string, loopVersion int64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID != opID {
		return
	}
	m.loopVersion = loopVersion
}

func (m *JsReloadManager) SetLoopInterrupt(opID string, loopVersion int64, interruptFn func(any)) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID != opID {
		return
	}
	m.loopVersion = loopVersion
	m.loopInterruptFn = interruptFn
}

func (m *JsReloadManager) SetPlan(opID string, totalScripts int, skipped []JsSkippedScriptInfo) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID != opID {
		return false
	}
	m.totalScripts = totalScripts
	m.loadedScripts = 0
	m.currentIndex = 0
	if len(skipped) > 0 {
		m.skippedScripts = append([]JsSkippedScriptInfo(nil), skipped...)
	} else {
		m.skippedScripts = []JsSkippedScriptInfo{}
	}
	if m.interruptRequested {
		return false
	}
	m.state = JsReloadStateLoading
	m.message = "正在加载 JS 扩展"
	return true
}

func (m *JsReloadManager) IsInterruptRequested(opID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.opID == opID && m.interruptRequested
}

func (m *JsReloadManager) NextExecID(opID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.execSeq++
	return fmt.Sprintf("%s-exec-%d", opID, m.execSeq)
}

func (m *JsReloadManager) BeginScript(
	opID string,
	execID string,
	loopVersion int64,
	index int,
	info *JsScriptInfo,
	interruptFn func(any),
) (*jsReloadInterruptToken, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID != opID || m.interruptRequested {
		return nil, false
	}

	now := time.Now()
	displayFile := filepath.Base(info.Filename)
	if displayFile == "" || displayFile == "." {
		displayFile = info.Filename
	}
	snap := JsReloadScriptSnapshot{
		ExecID:      execID,
		Name:        info.Name,
		Author:      info.Author,
		Filename:    info.Filename,
		DisplayFile: displayFile,
		StartedAt:   now.UnixMilli(),
		ElapsedMs:   0,
	}
	token := &jsReloadInterruptToken{
		opID:        opID,
		execID:      execID,
		loopVersion: loopVersion,
	}
	m.state = JsReloadStateLoading
	m.loopVersion = loopVersion
	m.currentIndex = index
	m.activeExec = &activeJsScriptExec{
		opID:        opID,
		execID:      execID,
		loopVersion: loopVersion,
		startedAt:   now,
		script:      snap,
		token:       token,
		interruptFn: interruptFn,
	}
	m.message = fmt.Sprintf("正在加载脚本 %s", displayFile)
	return token, true
}

func (m *JsReloadManager) EndScript(
	opID string,
	execID string,
	loopVersion int64,
) (bool, *JsReloadScriptSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID != opID {
		return false, nil
	}
	if m.activeExec == nil || m.activeExec.execID != execID || m.activeExec.loopVersion != loopVersion {
		return m.interruptRequested, nil
	}

	snap := m.activeExec.script
	snap.ElapsedMs = max(time.Since(m.activeExec.startedAt).Milliseconds(), 0)
	wasInterrupted := m.activeExec.interrupted || m.interruptRequested
	m.activeExec = nil
	if !wasInterrupted {
		m.loadedScripts++
	}
	return wasInterrupted, &snap
}

func (m *JsReloadManager) RequestInterrupt(req JsInterruptRequest) (JsReloadSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if req.OpID == "" {
		return m.snapshotLocked(), false, ErrJsReloadInvalidInterruptReq
	}

	switch m.state {
	case JsReloadStatePreparing:
		if req.OpID != m.opID {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		if req.ExecID != "" {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		if req.LoopVersion > 0 && m.loopVersion > 0 && req.LoopVersion != m.loopVersion {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		m.interruptRequested = true
		m.interruptRequestedAt = time.Now()
		m.state = JsReloadStateInterrupting
		m.message = "已请求中断，正在等待当前操作返回"
		return m.snapshotLocked(), false, nil

	case JsReloadStateLoading:
		if req.OpID != m.opID {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		if m.activeExec != nil {
			if req.ExecID == "" || req.ExecID != m.activeExec.execID {
				return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
			}
			if req.LoopVersion <= 0 || req.LoopVersion != m.activeExec.loopVersion {
				return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
			}
			m.interruptRequested = true
			m.interruptRequestedAt = time.Now()
			m.activeExec.interrupted = true
			m.state = JsReloadStateInterrupting
			m.message = "已请求中断，正在等待当前操作返回"
			if m.activeExec.interruptFn != nil {
				m.activeExec.interruptFn(m.activeExec.token)
			}
			return m.snapshotLocked(), false, nil
		}
		// 处于两份脚本之间的空隙：若指定了某个已结束的 execId 则拒绝，避免误伤下一脚本。
		if req.ExecID != "" {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		if req.LoopVersion > 0 && m.loopVersion > 0 && req.LoopVersion != m.loopVersion {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		m.interruptRequested = true
		m.interruptRequestedAt = time.Now()
		m.state = JsReloadStateInterrupting
		m.message = "已请求中断，正在等待当前操作返回"
		if m.loopInterruptFn != nil {
			m.loopInterruptFn(&jsReloadInterruptToken{
				opID:        m.opID,
				loopVersion: m.loopVersion,
			})
		}
		return m.snapshotLocked(), false, nil

	case JsReloadStateInterrupting:
		if req.OpID != m.opID {
			return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
		}
		if m.activeExec != nil {
			if req.ExecID != "" && req.ExecID != m.activeExec.execID {
				return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
			}
			if req.LoopVersion > 0 && req.LoopVersion != m.activeExec.loopVersion {
				return m.snapshotLocked(), false, ErrJsReloadInterruptMismatch
			}
		}
		return m.snapshotLocked(), true, nil

	case JsReloadStateIdle, JsReloadStateInterrupted, JsReloadStateCompleted, JsReloadStateFailed:
		return m.snapshotLocked(), false, ErrJsReloadNotActive
	default:
		return m.snapshotLocked(), false, ErrJsReloadNotActive
	}
}

func (m *JsReloadManager) MarkCompleted(opID string) JsReloadSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID == opID {
		m.state = JsReloadStateCompleted
		m.finishedAt = time.Now()
		m.activeExec = nil
		m.loopInterruptFn = nil
		m.interruptedScript = nil
		m.interruptRequested = false
		m.runtimeActive = true
		m.keepStopped = false
		m.errText = ""
		if len(m.skippedScripts) > 0 {
			m.message = fmt.Sprintf("重载完成，本次跳过 %d 个脚本", len(m.skippedScripts))
		} else {
			m.message = "JS 扩展已重载"
		}
	}
	return m.snapshotLocked()
}

func (m *JsReloadManager) MarkInterrupted(opID string, script *JsReloadScriptSnapshot) JsReloadSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID == opID {
		m.state = JsReloadStateInterrupted
		m.finishedAt = time.Now()
		m.activeExec = nil
		m.loopInterruptFn = nil
		m.runtimeActive = false
		m.keepStopped = false
		m.errText = ""
		if script != nil {
			cp := *script
			m.interruptedScript = &cp
			m.message = fmt.Sprintf("本次重载已在脚本 %s 处中断，JS 扩展暂时停止", cp.DisplayFile)
		} else {
			m.interruptedScript = nil
			m.message = "本次重载已中断，JS 扩展暂时停止"
		}
	}
	return m.snapshotLocked()
}

func (m *JsReloadManager) MarkFailed(opID string, errMsg string) JsReloadSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.opID == opID {
		m.state = JsReloadStateFailed
		m.finishedAt = time.Now()
		m.activeExec = nil
		m.loopInterruptFn = nil
		m.runtimeActive = false
		m.keepStopped = false
		m.errText = errMsg
		m.message = "JS 扩展重载失败"
	}
	return m.snapshotLocked()
}

func (m *JsReloadManager) MarkKeepStopped() (JsReloadSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state != JsReloadStateInterrupted {
		return m.snapshotLocked(), false
	}
	m.keepStopped = true
	m.runtimeActive = false
	m.message = "JS 扩展当前保持停止状态，原有配置已保留"
	return m.snapshotLocked(), true
}

func (m *JsReloadManager) MarkShutdown() JsReloadSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.state = JsReloadStateIdle
	m.activeExec = nil
	m.loopInterruptFn = nil
	m.interruptedScript = nil
	m.interruptRequested = false
	m.runtimeActive = false
	m.keepStopped = false
	m.skippedScripts = []JsSkippedScriptInfo{}
	m.message = "JS 扩展已关闭"
	m.errText = ""
	return m.snapshotLocked()
}

func (m *JsReloadManager) MarkRuntimeActive(active bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runtimeActive = active
}

func (m *JsReloadManager) Snapshot() JsReloadSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func (m *JsReloadManager) snapshotLocked() JsReloadSnapshot {
	snap := JsReloadSnapshot{
		State:              m.state,
		OpID:               m.opID,
		Trigger:            m.trigger,
		LoopVersion:        m.loopVersion,
		TotalScripts:       m.totalScripts,
		LoadedScripts:      m.loadedScripts,
		CurrentIndex:       m.currentIndex,
		InterruptRequested: m.interruptRequested,
		RuntimeActive:      m.runtimeActive,
		KeepStopped:        m.keepStopped,
		SkippedScripts:     append([]JsSkippedScriptInfo{}, m.skippedScripts...),
		Message:            m.message,
		Error:              m.errText,
	}
	if !m.startedAt.IsZero() {
		snap.StartedAt = m.startedAt.UnixMilli()
		if !m.finishedAt.IsZero() {
			snap.FinishedAt = m.finishedAt.UnixMilli()
			snap.ElapsedMs = max(m.finishedAt.Sub(m.startedAt).Milliseconds(), 0)
		} else {
			snap.ElapsedMs = max(time.Since(m.startedAt).Milliseconds(), 0)
		}
	}
	if !m.interruptRequestedAt.IsZero() {
		snap.InterruptRequestedAt = m.interruptRequestedAt.UnixMilli()
	}
	if m.activeExec != nil {
		cur := m.activeExec.script
		cur.ElapsedMs = max(time.Since(m.activeExec.startedAt).Milliseconds(), 0)
		snap.CurrentScript = &cur
	}
	if m.interruptedScript != nil {
		cp := *m.interruptedScript
		snap.InterruptedScript = &cp
	}
	return snap
}

func normalizeJsScriptTarget(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	return path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
}

func jsScriptDepKey(author, name string) string {
	return author + ":" + name
}

// computeSkippedJsScripts 计算本次恢复需要跳过的目标脚本及其所有传递依赖方。
// 该计算仅作用于当前恢复轮次，不修改 DisabledJsScripts 持久化配置。
func computeSkippedJsScripts(
	sorted []*JsScriptInfo,
	requestedSkip []string,
	isEnabled func(*JsScriptInfo) bool,
) (map[*JsScriptInfo]JsSkippedScriptInfo, []JsSkippedScriptInfo) {
	skipMap := make(map[*JsScriptInfo]JsSkippedScriptInfo)
	if len(requestedSkip) == 0 || len(sorted) == 0 {
		return skipMap, nil
	}

	targetPaths := make(map[string]bool, len(requestedSkip))
	targetRaw := make(map[string]bool, len(requestedSkip))
	for _, raw := range requestedSkip {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		targetRaw[trimmed] = true
		targetPaths[normalizeJsScriptTarget(trimmed)] = true
	}
	if len(targetRaw) == 0 {
		return skipMap, nil
	}

	skippedKeys := make(map[string]string) // depKey -> display label
	skippedList := make([]JsSkippedScriptInfo, 0, len(requestedSkip))

	// 第一轮：标记直接指定的脚本。
	for _, script := range sorted {
		if script == nil {
			continue
		}
		normFile := normalizeJsScriptTarget(script.Filename)
		depKey := jsScriptDepKey(script.Author, script.Name)
		if targetPaths[normFile] || targetRaw[script.Filename] || targetRaw[depKey] || targetRaw[script.Name] {
			entry := JsSkippedScriptInfo{
				Name:     script.Name,
				Author:   script.Author,
				Filename: script.Filename,
				Reason:   "本次恢复由骰主选择跳过",
			}
			skipMap[script] = entry
			skippedList = append(skippedList, entry)
			skippedKeys[depKey] = depKey
		}
	}

	if len(skipMap) == 0 {
		return skipMap, nil
	}

	// 第二轮：按拓扑顺序向后传播，同步跳过依赖已跳过脚本的其他启用脚本。
	changed := true
	for changed {
		changed = false
		for _, script := range sorted {
			if script == nil {
				continue
			}
			if isEnabled != nil {
				if !isEnabled(script) {
					continue
				}
			} else if !script.Enable {
				continue
			}
			if _, already := skipMap[script]; already {
				continue
			}
			for _, dep := range script.Depends {
				depKey := jsScriptDepKey(dep.Author, dep.Name)
				if _, depSkipped := skippedKeys[depKey]; depSkipped {
					entry := JsSkippedScriptInfo{
						Name:     script.Name,
						Author:   script.Author,
						Filename: script.Filename,
						Reason:   fmt.Sprintf("依赖的脚本「%s」本次已跳过", depKey),
					}
					skipMap[script] = entry
					skippedList = append(skippedList, entry)
					skippedKeys[jsScriptDepKey(script.Author, script.Name)] = depKey
					changed = true
					break
				}
			}
		}
	}

	return skipMap, skippedList
}
