package dice

import (
	"fmt"
	"strconv"
	"strings"

	ds "github.com/sealdice/dicescript"
)

const inlineScriptRepeatTooManyError = "<%脚本错误-次数超过上限%>"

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

		times, ok := parseInlineScriptRepeatTimes(ctx, part.count)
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
		var got string
		var err error
		if part.independent {
			got, err = repeatInlineScriptIndependently(ctx, part.body, times, evalBody)
		} else {
			got, err = repeatInlineScriptContinuously(ctx, part.body, times, evalBody)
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

func parseInlineScriptRepeatTimes(ctx *MsgContext, raw string) (uint64, bool) {
	times, err := strconv.ParseUint(raw, 10, 64)
	maxTimes := ctx.Dice.Config.MaxExecuteTime
	if maxTimes <= 0 {
		maxTimes = DefaultConfig.MaxExecuteTime
	}
	if err != nil || times > uint64(^uint(0)>>1) || (times > 1 && times > uint64(maxTimes)) {
		return 0, false
	}
	return times, true
}

func repeatInlineScriptContinuously(
	ctx *MsgContext,
	body string,
	times uint64,
	eval inlineScriptEvaluator,
) (string, error) {
	var out strings.Builder
	for range times {
		got, err := eval(ctx, body)
		out.WriteString(got)
		if err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func repeatInlineScriptIndependently(
	ctx *MsgContext,
	body string,
	times uint64,
	eval inlineScriptEvaluator,
) (string, error) {
	savedVM := ctx.vm
	var baselineAttrs *ds.ValueMap
	if savedVM != nil {
		baselineAttrs = cloneScriptValueMap(savedVM.Attrs)
	}

	var originalTemp *ds.ValueMap
	var baselineTemp *ds.ValueMap
	if ctx.Player != nil {
		originalTemp = ctx.Player.ValueMapTemp
		baselineTemp = cloneScriptValueMap(originalTemp)
	}
	attrSnapshots := snapshotInlineScriptAttrs(ctx)

	defer func() {
		ctx.vm = savedVM
		if ctx.Player != nil {
			ctx.Player.ValueMapTemp = originalTemp
		}
		restoreInlineScriptAttrs(attrSnapshots)
	}()

	var out strings.Builder
	for range times {
		if ctx.Player != nil {
			if originalTemp == nil {
				ctx.Player.ValueMapTemp = nil
			} else {
				ctx.Player.ValueMapTemp = cloneScriptValueMap(baselineTemp)
			}
		}

		// 每次执行都使用全新的 dicescript 上下文，保留模板外层传入的局部变量作为初始值。
		ctx.vm = nil
		ctx.CreateVmIfNotExists()
		if savedVM != nil {
			ctx.vm.Config = savedVM.Config
			ctx.vm.RandSrc = savedVM.RandSrc
		}
		if baselineAttrs != nil {
			ctx.vm.Attrs.Range(func(name string, _ *ds.VMValue) bool {
				ctx.vm.Attrs.Delete(name)
				return true
			})
			copyScriptValueMap(ctx.vm.Attrs, baselineAttrs)
		}

		got, err := eval(ctx, body)
		out.WriteString(got)

		// 只隔离脚本变量，不重置随机源；每次执行消耗的随机数仍会正常推进。
		restoreInlineScriptAttrs(attrSnapshots)
		if err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func cloneScriptValueMap(src *ds.ValueMap) *ds.ValueMap {
	dst := &ds.ValueMap{}
	copyScriptValueMap(dst, src)
	return dst
}

func copyScriptValueMap(dst, src *ds.ValueMap) {
	if src == nil {
		return
	}
	src.Range(func(name string, value *ds.VMValue) bool {
		if value != nil {
			dst.Store(name, value.Clone())
		}
		return true
	})
}

type inlineScriptAttrSnapshot struct {
	item         *AttributesItem
	values       map[string]*ds.VMValue
	lastModified int64
	lastUsed     int64
	isSaved      bool
}

// snapshotInlineScriptAttrs 保存独立执行可能写入的角色、个人和群永久变量。
// 每次执行后恢复，确保独立执行的赋值不会影响同组的下一次执行或其他消息。
func snapshotInlineScriptAttrs(ctx *MsgContext) []inlineScriptAttrSnapshot {
	if ctx.Dice == nil || ctx.Dice.AttrsManager == nil {
		return nil
	}
	am := ctx.Dice.AttrsManager
	seen := make(map[*AttributesItem]bool)
	var result []inlineScriptAttrSnapshot
	add := func(item *AttributesItem, err error) {
		if err != nil || item == nil || seen[item] {
			return
		}
		seen[item] = true
		values := make(map[string]*ds.VMValue)
		item.valueMap.Range(func(name string, value *ds.VMValue) bool {
			if value != nil {
				values[name] = value.Clone()
			}
			return true
		})
		result = append(result, inlineScriptAttrSnapshot{
			item:         item,
			values:       values,
			lastModified: item.LastModifiedTime,
			lastUsed:     item.LastUsedTime,
			isSaved:      item.IsSaved,
		})
	}

	addById := func(id string) {
		if item, ok := am.m.Load(id); ok && item != nil {
			add(item, nil)
			return
		}
		// 尚未缓存的数据需要访问数据库；没有数据库的轻量测试环境不主动创建空记录。
		if am.db != nil {
			add(am.LoadById(id))
		}
	}
	if ctx.Player != nil && ctx.Group != nil {
		if ctx.IsCompatibilityTest {
			addById(fmt.Sprintf("%s-%s", ctx.Group.GroupID, am.UIDConvert(ctx.Player.UserID)))
		} else if am.db != nil {
			add(am.LoadByCtx(ctx))
		}
	}
	if ctx.Player != nil && ctx.Session != nil {
		addById(ctx.Player.UserID)
	}
	if ctx.Group != nil {
		addById(ctx.Group.GroupID)
	}
	return result
}

func restoreInlineScriptAttrs(snapshots []inlineScriptAttrSnapshot) {
	for _, snapshot := range snapshots {
		item := snapshot.item
		var extra []string
		item.valueMap.Range(func(name string, _ *ds.VMValue) bool {
			if _, ok := snapshot.values[name]; !ok {
				extra = append(extra, name)
			}
			return true
		})
		for _, name := range extra {
			item.valueMap.Delete(name)
		}
		for name, value := range snapshot.values {
			item.valueMap.Store(name, value.Clone())
		}
		item.LastModifiedTime = snapshot.lastModified
		item.LastUsedTime = snapshot.lastUsed
		item.IsSaved = snapshot.isSaved
	}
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
