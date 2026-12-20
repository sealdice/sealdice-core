package dice

import (
	"errors"
	"strconv"
	"strings"
	"time"

	ds "github.com/sealdice/dicescript"
)

const inlineScriptRepeatTooManyError = "<%脚本错误-次数超过上限%>"

const (
	inlineScriptRepeatMaxDuration   = 5 * time.Second
	inlineScriptRepeatMaxOutput     = 4 << 20
	inlineScriptRepeatMaxConcurrent = 32
)

var (
	inlineScriptRepeatSlots        = make(chan struct{}, inlineScriptRepeatMaxConcurrent)
	errInlineScriptRepeatBusy      = errors.New("<%脚本错误-重复执行任务过多，请稍后重试%>")
	errInlineScriptRepeatTimeout   = errors.New("<%脚本错误-重复执行超时%>")
	errInlineScriptRepeatOutputMax = errors.New("<%脚本错误-重复输出超过上限%>")
)

type inlineScriptEvaluator func(ctx *MsgContext, text string) (string, error)

type inlineScriptPart struct {
	text string

	// 以下字段仅当本段是 N#{...} 或 N#{%...%} 时有效。
	repeat      bool
	count       string
	body        string
	independent bool
}

// formatInlineScriptRepeats 在最外层模板中查找 N#{脚本} 与 N#{%脚本%}。
// 普通模板块会作为一个整体跳过，因此块内脚本字符串中出现的 N# 不会被当成重复语法。
func formatInlineScriptRepeats(ctx *MsgContext, s string, eval inlineScriptEvaluator) (string, error) {
	var out strings.Builder
	for _, part := range splitInlineScriptRepeats(s) {
		if !part.repeat {
			if part.text == "" {
				continue
			}
			got, err := eval(ctx, part.text)
			out.WriteString(got)
			if err != nil {
				return out.String(), err
			}
			continue
		}

		times, ok := parseInlineScriptRepeatTimes(part.count)
		if !ok {
			out.WriteString(inlineScriptRepeatTooManyError)
			continue
		}
		if times == 0 {
			continue
		}

		// splitInlineScriptRepeats 取出的是模板块内部脚本，交回原引擎时补上模板括号。
		evalBody := func(ctx *MsgContext, body string) (string, error) {
			return eval(ctx, "{"+body+"}")
		}
		budget := newInlineScriptRepeatBudget(time.Now, inlineScriptRepeatMaxDuration, inlineScriptRepeatMaxOutput)
		var got string
		var err error
		if part.independent {
			got, err = repeatInlineScriptIndependently(ctx, part.body, times, evalBody, budget)
		} else {
			got, err = repeatInlineScriptContinuously(ctx, part.body, times, evalBody, budget)
		}
		out.WriteString(got)
		if err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func hasInlineScriptRepeat(s string) bool {
	for _, part := range splitInlineScriptRepeats(s) {
		if part.repeat {
			return true
		}
	}
	return false
}

// diceExprTextBaseRepeats 处理 .text 和 runText 使用的文本求值入口。
// 每次对片段求值仍走原引擎，最后以完整拼接文本作为返回值。
func diceExprTextBaseRepeats(ctx *MsgContext, s string, flags RollExtraFlags) (*VMResultV2m, string, error) {
	var lastResult *VMResultV2m
	var lastDetail string
	eval := func(ctx *MsgContext, text string) (string, error) {
		result, detail, err := diceExprEvalBase(ctx, "\x1e"+text+"\x1e", flags, false)
		if result != nil {
			lastResult = result
			lastDetail = detail
		}
		if err != nil {
			return "", err
		}
		return result.ToString(), nil
	}

	out, err := formatInlineScriptRepeats(ctx, s, eval)
	if err != nil {
		return nil, lastDetail, err
	}
	result := &VMResultV2m{
		VMValue:      ds.NewStrVal(out),
		vm:           ctx.vm,
		textOverride: &out,
	}
	if lastResult != nil {
		result.legacy = lastResult.legacy
		result.cocPrefix = lastResult.cocPrefix
		result.errV2 = lastResult.errV2
	}
	return result, lastDetail, nil
}

func parseInlineScriptRepeatTimes(raw string) (uint64, bool) {
	times, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return times, true
}

// inlineScriptRepeatBudget 为一次重复脚本调用限制总时长和累计输出大小。
type inlineScriptRepeatBudget struct {
	now       func() time.Time
	deadline  time.Time
	remaining int
}

func newInlineScriptRepeatBudget(now func() time.Time, maxDuration time.Duration, maxOutput int) *inlineScriptRepeatBudget {
	if now == nil {
		now = time.Now
	}
	return &inlineScriptRepeatBudget{
		now:       now,
		deadline:  now().Add(maxDuration),
		remaining: maxOutput,
	}
}

func (b *inlineScriptRepeatBudget) checkTimeout() error {
	if !b.now().Before(b.deadline) {
		return errInlineScriptRepeatTimeout
	}
	return nil
}

func (b *inlineScriptRepeatBudget) write(out *strings.Builder, text string) error {
	if len(text) > b.remaining {
		return errInlineScriptRepeatOutputMax
	}
	out.WriteString(text)
	b.remaining -= len(text)
	return nil
}

func acquireInlineScriptRepeatSlot() (func(), error) {
	select {
	case inlineScriptRepeatSlots <- struct{}{}:
		return func() { <-inlineScriptRepeatSlots }, nil
	default:
		return nil, errInlineScriptRepeatBusy
	}
}

func repeatInlineScriptContinuously(
	ctx *MsgContext,
	body string,
	times uint64,
	eval inlineScriptEvaluator,
	budget *inlineScriptRepeatBudget,
) (string, error) {
	release, err := acquireInlineScriptRepeatSlot()
	if err != nil {
		return "", err
	}
	defer release()

	var out strings.Builder
	if vm := ctx.vm; vm != nil {
		savedOpCount := vm.NumOpCount
		// 连续执行共享变量，但每一轮都是独立的一次脚本调用。不要让它占用
		// 模板其它部分的算力额度；单轮内部的死循环仍受 OpCountLimit 保护。
		defer func() { vm.NumOpCount = savedOpCount }()
	}
	for range times {
		if err := budget.checkTimeout(); err != nil {
			return out.String(), err
		}
		if ctx.vm != nil {
			ctx.vm.NumOpCount = 0
		}
		got, err := eval(ctx, body)
		if writeErr := budget.write(&out, got); writeErr != nil {
			return out.String(), writeErr
		}
		if err != nil {
			return out.String(), err
		}
		if timeoutErr := budget.checkTimeout(); timeoutErr != nil {
			return out.String(), timeoutErr
		}
	}
	return out.String(), nil
}

func repeatInlineScriptIndependently(
	ctx *MsgContext,
	body string,
	times uint64,
	eval inlineScriptEvaluator,
	budget *inlineScriptRepeatBudget,
) (string, error) {
	release, err := acquireInlineScriptRepeatSlot()
	if err != nil {
		return "", err
	}
	defer release()

	// 每一轮都在私有消息上下文中执行。工作 VM、角色卡副本和临时变量表均不
	// 与原上下文共享，因此脚本对数组、字典或持久化变量的写入不会外泄。
	worker, baselineAttrs, baselineTemp := newInlineScriptIsolatedContext(ctx)
	workerVM := worker.vm

	var workingTemp *ds.ValueMap
	if worker.Player != nil && baselineTemp != nil {
		workingTemp = &ds.ValueMap{}
	}

	var out strings.Builder
	for range times {
		if err := budget.checkTimeout(); err != nil {
			return out.String(), err
		}
		if worker.Player != nil {
			if baselineTemp == nil {
				worker.Player.ValueMapTemp = nil
			} else {
				resetScriptValueMap(workingTemp, baselineTemp)
				worker.Player.ValueMapTemp = workingTemp
			}
		}

		// 复用工作 VM，但每轮恢复模板外层传入的局部变量和 VM 的单次执行状态。
		resetInlineScriptIsolatedAttrs(worker)
		resetScriptValueMap(workerVM.Attrs, baselineAttrs)
		workerVM.NumOpCount = 0
		workerVM.IsComputedLoaded = false
		workerVM.Error = nil
		workerVM.Ret = nil
		workerVM.DetailSpans = nil
		clear(workerVM.CustomFlag)

		got, err := eval(worker, body)
		if writeErr := budget.write(&out, got); writeErr != nil {
			return out.String(), writeErr
		}
		if err != nil {
			return out.String(), err
		}
		if timeoutErr := budget.checkTimeout(); timeoutErr != nil {
			return out.String(), timeoutErr
		}
	}
	return out.String(), nil
}

func cloneScriptValueMap(src *ds.ValueMap) *ds.ValueMap {
	state := newInlineScriptCloneState()
	return cloneInlineScriptValueMap(src, state)
}

// resetScriptValueMap 将 dst 的键值恢复到只读基线。每轮重新深拷贝可变值，
// 避免脚本原地修改数组或字典后污染下一轮以及调用方的基线。
func resetScriptValueMap(dst, baseline *ds.ValueMap) {
	if dst == nil {
		return
	}
	var extra []string
	dst.Range(func(name string, _ *ds.VMValue) bool {
		if _, ok := baseline.Load(name); !ok {
			extra = append(extra, name)
		}
		return true
	})
	for _, name := range extra {
		dst.Delete(name)
	}
	state := newInlineScriptCloneState()
	baseline.Range(func(name string, value *ds.VMValue) bool {
		if value != nil {
			dst.Store(name, cloneInlineScriptValue(value, state))
		}
		return true
	})
}

type inlineScriptCloneState struct {
	values   map[*ds.VMValue]*ds.VMValue
	arrays   map[*ds.ArrayData]*ds.ArrayData
	dicts    map[*ds.DictData]*ds.DictData
	computed map[*ds.ComputedData]*ds.ComputedData
}

func newInlineScriptCloneState() *inlineScriptCloneState {
	return &inlineScriptCloneState{
		values:   make(map[*ds.VMValue]*ds.VMValue),
		arrays:   make(map[*ds.ArrayData]*ds.ArrayData),
		dicts:    make(map[*ds.DictData]*ds.DictData),
		computed: make(map[*ds.ComputedData]*ds.ComputedData),
	}
}

// cloneInlineScriptValue 深拷贝脚本中的数组、字典与计算值。变量赋值可能产生
// 不同的 VMValue 包装却共享同一个底层容器，因此还要按容器身份去重，才能保留
// 同一轮内的别名关系。函数、原生对象等带宿主状态的值继续共享。
func cloneInlineScriptValue(value *ds.VMValue, state *inlineScriptCloneState) *ds.VMValue {
	if value == nil {
		return nil
	}
	if copied, ok := state.values[value]; ok {
		return copied
	}
	copied := &ds.VMValue{TypeId: value.TypeId, Value: value.Value}
	state.values[value] = copied
	switch data := value.Value.(type) {
	case *ds.ArrayData:
		if data == nil {
			copied.Value = (*ds.ArrayData)(nil)
			break
		}
		if cloned, ok := state.arrays[data]; ok {
			copied.Value = cloned
			break
		}
		array := &ds.ArrayData{List: make([]*ds.VMValue, len(data.List))}
		state.arrays[data] = array
		copied.Value = array
		for i, item := range data.List {
			array.List[i] = cloneInlineScriptValue(item, state)
		}
	case *ds.DictData:
		if data == nil {
			copied.Value = (*ds.DictData)(nil)
			break
		}
		if cloned, ok := state.dicts[data]; ok {
			copied.Value = cloned
			break
		}
		dict := &ds.DictData{Dict: &ds.ValueMap{}}
		state.dicts[data] = dict
		copied.Value = dict
		copyClonedInlineScriptValueMap(dict.Dict, data.Dict, state)
	case *ds.ComputedData:
		if data == nil {
			copied.Value = (*ds.ComputedData)(nil)
			break
		}
		if cloned, ok := state.computed[data]; ok {
			copied.Value = cloned
			break
		}
		computed := &ds.ComputedData{Expr: data.Expr, Attrs: &ds.ValueMap{}}
		state.computed[data] = computed
		copied.Value = computed
		copyClonedInlineScriptValueMap(computed.Attrs, data.Attrs, state)
	}
	return copied
}

func copyClonedInlineScriptValueMap(dst, src *ds.ValueMap, state *inlineScriptCloneState) {
	if src == nil {
		return
	}
	src.Range(func(name string, value *ds.VMValue) bool {
		if value != nil {
			dst.Store(name, cloneInlineScriptValue(value, state))
		}
		return true
	})
}

func cloneInlineScriptValueMap(src *ds.ValueMap, state *inlineScriptCloneState) *ds.ValueMap {
	dst := &ds.ValueMap{}
	copyClonedInlineScriptValueMap(dst, src, state)
	return dst
}

func splitInlineScriptRepeats(s string) []inlineScriptPart {
	var parts []inlineScriptPart
	literalStart := 0
	emitLiteral := func(end int) {
		if end > literalStart {
			parts = append(parts, inlineScriptPart{text: s[literalStart:end]})
		}
	}

	for i := 0; i < len(s); {
		if s[i] == '{' {
			if end, ok := skipInlineScriptTemplate(s, i); ok {
				i = end
				continue
			}
			i++
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}

		countStart := i
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		countEnd := i
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '#' {
			continue
		}

		open := i + 1
		for open < len(s) && (s[open] == ' ' || s[open] == '\t' || s[open] == '\r' || s[open] == '\n') {
			open++
		}
		if open >= len(s) || s[open] != '{' {
			continue
		}
		var end int
		var ok bool
		independent := open+1 < len(s) && s[open+1] == '%'
		if independent {
			end, ok = skipInlineScriptStatement(s, open)
		} else {
			end, ok = skipInlineScriptBlock(s, open)
		}
		if !ok {
			i = open + 1
			continue
		}

		emitLiteral(countStart)
		bodyStart := open + 1
		bodyEnd := end - 1
		if independent {
			bodyStart = open + 2
			bodyEnd = end - 2
		}
		parts = append(parts, inlineScriptPart{
			repeat:      true,
			count:       s[countStart:countEnd],
			body:        s[bodyStart:bodyEnd],
			independent: independent,
		})
		literalStart = end
		i = end
	}
	emitLiteral(len(s))
	return parts
}

func skipInlineScriptTemplate(s string, start int) (int, bool) {
	if start+1 < len(s) && s[start+1] == '%' {
		return skipInlineScriptStatement(s, start)
	}
	return skipInlineScriptBlock(s, start)
}

// skipInlineScriptBlock 从 "{" 扫描到配对的 "}"，忽略字符串及反引号模板中的括号。
func skipInlineScriptBlock(s string, start int) (int, bool) {
	depth := 0
	for i := start; i < len(s); {
		if s[i] == '/' && i+1 < len(s) && s[i+1] == '/' {
			i = skipInlineScriptLineComment(s, i)
			continue
		}
		switch s[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
			if depth == 0 {
				return i, true
			}
		case '\'', '"':
			end, ok := skipInlineScriptQuoted(s, i)
			if !ok {
				return len(s), false
			}
			i = end
		case '`':
			end, ok := skipInlineScriptBacktick(s, i)
			if !ok {
				return len(s), false
			}
			i = end
		default:
			i++
		}
	}
	return len(s), false
}

// skipInlineScriptStatement 从 "{%" 扫描到同层的 "%}"。
func skipInlineScriptStatement(s string, start int) (int, bool) {
	depth := 0
	for i := start + 2; i < len(s); {
		if s[i] == '/' && i+1 < len(s) && s[i+1] == '/' {
			i = skipInlineScriptLineComment(s, i)
			continue
		}
		switch s[i] {
		case '{':
			depth++
			i++
		case '}':
			if depth > 0 {
				depth--
			}
			i++
		case '\'', '"':
			end, ok := skipInlineScriptQuoted(s, i)
			if !ok {
				return len(s), false
			}
			i = end
		case '`':
			end, ok := skipInlineScriptBacktick(s, i)
			if !ok {
				return len(s), false
			}
			i = end
		case '%':
			if depth == 0 && i+1 < len(s) && s[i+1] == '}' {
				return i + 2, true
			}
			i++
		default:
			i++
		}
	}
	return len(s), false
}

func skipInlineScriptLineComment(s string, start int) int {
	for i := start + 2; i < len(s); i++ {
		if s[i] == '\n' || s[i] == '\r' {
			return i + 1
		}
	}
	return len(s)
}

func skipInlineScriptQuoted(s string, start int) (int, bool) {
	quote := s[start]
	for i := start + 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == quote {
			return i + 1, true
		}
	}
	return len(s), false
}

func skipInlineScriptBacktick(s string, start int) (int, bool) {
	for i := start + 1; i < len(s); {
		switch s[i] {
		case '\\':
			i += 2
		case '`':
			return i + 1, true
		case '{':
			var end int
			var ok bool
			if i+1 < len(s) && s[i+1] == '%' {
				end, ok = skipInlineScriptStatement(s, i)
			} else {
				end, ok = skipInlineScriptBlock(s, i)
			}
			if !ok {
				return len(s), false
			}
			i = end
		default:
			i++
		}
	}
	return len(s), false
}
