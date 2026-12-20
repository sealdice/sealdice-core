//nolint:testpackage // Exercise actual deck loading and inline draw formatting.
package dice

import (
	"strings"
	"testing"
)

func newInlineDrawTestDice(t *testing.T) *Dice {
	t.Helper()
	d := mmapTestDice(t)
	setupBaseTextTemplate(d)
	d.GenerateTextMap()
	mmapWrite(t, "data/decks/inline-draw.json", `{
		"答案": ["甲"],
		"2-答案": ["数字开头的牌组"],
		"2": ["表达式的结果"],
		"g": ["甲", "乙", "丙", "丁", "戊", "己"]
	}`)
	DeckReload(d)
	if len(d.DeckListSnapshot()) != 1 {
		t.Fatalf("failed to load inline draw test deck")
	}
	return d
}

func TestCompatibleReplaceInlineDrawCount(t *testing.T) {
	d := newInlineDrawTestDice(t)
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "原有单次调用", input: "前#{DRAW-答案}后", want: "前甲后"},
		{name: "显式调用一次", input: "前1#{DRAW-答案}后", want: "前甲后"},
		{name: "连续调用三次", input: "前3#{DRAW-答案}后", want: "前甲\n\n甲\n\n甲后"},
		{name: "数字和井号之间保留空格", input: "前3 #{DRAW-答案}后", want: "前甲\n\n甲\n\n甲后"},
		{name: "数字和井号之间保留制表符", input: "2\t#{DRAW-答案}", want: "甲\n\n甲"},
		{name: "同一段文本多个调用", input: "2#{DRAW-答案}和#{DRAW-答案}", want: "甲\n\n甲和甲"},
		{name: "次数为零", input: "前0#{DRAW-答案}后", want: "前后"},
		{name: "次数前导零", input: "002#{DRAW-答案}", want: "甲\n\n甲"},
		{name: "无次数时保留原有空格", input: "前 #{DRAW-答案}后", want: "前 甲后"},
		{name: "次数前有文字时不误匹配", input: "第3次 #{DRAW-答案}", want: "第3次 甲"},
		{name: "牌组名本身以数字开头", input: "#{DRAW-2-答案}", want: "数字开头的牌组"},
		{name: "重复调用带表达式的牌组名", input: "2#{DRAW-{1+1}}", want: "表达式的结果\n\n表达式的结果"},
		{name: "普通次数命令不被消费", input: "3#.draw 答案", want: "3#.draw 答案"},
		{name: "未知牌组只报告一次", input: "2#{DRAW-不存在}", want: "<%未知牌组-不存在%>"},
		{name: "零次不查询牌组", input: "0#{DRAW-不存在}", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &MsgContext{Dice: d}
			if got := CompatibleReplace(ctx, tt.input); got != tt.want {
				t.Fatalf("CompatibleReplace(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCompatibleReplaceInlineDrawLimit(t *testing.T) {
	d := newInlineDrawTestDice(t)
	d.Config.MaxExecuteTime = 1
	d.Config.MaxDeckDrawCount = 2
	ctx := &MsgContext{Dice: d}
	d.TextMapRaw["其它"]["抽牌_轮数过多警告"] = TextTemplateItemList{{"牌堆警告，请求了{$t次数}次", 1}}
	d.GenerateTextMap()
	wantWarning := "牌堆警告，请求了3次"

	if got := CompatibleReplace(ctx, "2#{DRAW-答案}"); got != "甲\n\n甲" {
		t.Fatalf("two draws result = %q", got)
	}
	for _, vmVersion := range []string{"v1", "v2"} {
		d.Config.VMVersionForCustomText = vmVersion
		if got := CompatibleReplace(ctx, "3#{DRAW-答案}"); got != wantWarning {
			t.Fatalf("over-limit inline draw (%s) result = %q, want %q", vmVersion, got, wantWarning)
		}
		hugeCount := "999999999999999999999999999999"
		hugeWarning := "牌堆警告，请求了" + hugeCount + "次"
		if got := CompatibleReplace(ctx, hugeCount+"#{DRAW-答案}"); got != hugeWarning {
			t.Fatalf("overflow inline draw (%s) result = %q, want %q", vmVersion, got, hugeWarning)
		}
	}

	// 零值按未配置处理，沿用牌堆的默认上限，而不是禁止所有重复抽取或回落到骰点轮数上限。
	d.Config.MaxDeckDrawCount = 0
	if got := CompatibleReplace(ctx, "3#{DRAW-答案}"); got != "甲\n\n甲\n\n甲" {
		t.Fatalf("default-limit result = %q", got)
	}
}

func TestCompatibleReplaceInlineDrawCallsDeckEachTime(t *testing.T) {
	d := newInlineDrawTestDice(t)
	got := CompatibleReplace(
		&MsgContext{Dice: d, diceRandSrc: newPCGDiceSource(7)},
		"3#{DRAW-g}",
	)

	// 用独立但同种子的上下文逐次调用，确认语法确实抽取了三次，而不是把一次结果复制三份。
	refCtx := &MsgContext{Dice: d, diceRandSrc: newPCGDiceSource(7)}
	results := make([]string, 0, 3)
	for range 3 {
		exists, result, err := deckDraw(refCtx, "g", false)
		if !exists || err != nil {
			t.Fatalf("reference draw failed: exists=%v err=%v", exists, err)
		}
		results = append(results, result)
	}
	want := strings.Join(results, DiceFormatTmpl(refCtx, "其它:抽牌_分隔符"))
	if got != want {
		t.Fatalf("repeated result = %q, want %q", got, want)
	}
	if results[0] == results[1] && results[1] == results[2] {
		t.Fatal("test seed produced identical values; choose a seed that exercises multiple draws")
	}
}

func TestCompatibleReplaceInlineDrawEvaluatesLeftToRight(t *testing.T) {
	d := newInlineDrawTestDice(t)
	got := CompatibleReplace(
		&MsgContext{Dice: d, diceRandSrc: newPCGDiceSource(7)},
		"左=#{DRAW-g} 右=#{DRAW-g}",
	)

	refCtx := &MsgContext{Dice: d, diceRandSrc: newPCGDiceSource(7)}
	results := make([]string, 0, 2)
	for range 2 {
		exists, result, err := deckDraw(refCtx, "g", false)
		if !exists || err != nil {
			t.Fatalf("reference draw failed: exists=%v err=%v", exists, err)
		}
		results = append(results, result)
	}
	want := "左=" + results[0] + " 右=" + results[1]
	if got != want {
		t.Fatalf("inline draw order = %q, want %q", got, want)
	}
	if results[0] == results[1] {
		t.Fatal("test seed produced identical values; choose a seed that exercises draw order")
	}
}

func TestDiceFormatInlineDrawCount(t *testing.T) {
	d := newInlineDrawTestDice(t)
	for _, format := range []struct {
		name string
		fn   func(*MsgContext, string) (string, error)
	}{
		{name: "V1", fn: DiceFormatV1},
		{name: "V2", fn: DiceFormatV2},
	} {
		t.Run(format.name, func(t *testing.T) {
			ctx := &MsgContext{Dice: d, diceRandSrc: newPCGDiceSource(7)}
			got, err := format.fn(ctx, "前3#{DRAW-答案}后")
			if err != nil {
				t.Fatal(err)
			}
			if got != "前甲\n\n甲\n\n甲后" {
				t.Fatalf("formatted result = %q", got)
			}
		})
	}
}
