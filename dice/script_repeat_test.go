//nolint:testpackage // Exercise both formatting engines and inspect parser tokens directly.
package dice

import (
	"reflect"
	"testing"

	ds "github.com/sealdice/dicescript"
)

func newScriptRepeatTestContext(t *testing.T) (*Dice, *MsgContext) {
	t.Helper()
	d := mmapTestDice(t)
	d.AttrsManager = &AttrsManager{}
	groupID := "UI-Group:测试群"
	userID := "UI:测试员"
	attrs := &AttributesItem{ID: groupID + "-" + userID, valueMap: &ds.ValueMap{}}
	d.AttrsManager.m.Store(attrs.ID, attrs)
	playerAttrs := &AttributesItem{ID: userID, valueMap: &ds.ValueMap{}}
	d.AttrsManager.m.Store(playerAttrs.ID, playerAttrs)
	groupAttrs := &AttributesItem{ID: groupID, valueMap: &ds.ValueMap{}}
	d.AttrsManager.m.Store(groupAttrs.ID, groupAttrs)
	ctx := &MsgContext{
		Dice:                d,
		Group:               &GroupInfo{GroupID: groupID},
		Player:              &GroupPlayerInfo{Name: "测试员", UserID: userID},
		EndPoint:            &EndPointInfo{},
		MessageType:         "private",
		IsCompatibilityTest: true,
		diceRandSrc:         newPCGDiceSource(7),
	}
	return d, ctx
}

func TestInlineScriptRepeatIndependentAndContinuous(t *testing.T) {
	for _, engine := range []struct {
		name string
		fn   func(*MsgContext, string) (string, error)
	}{
		{name: "V1", fn: DiceFormatV1},
		{name: "V2", fn: DiceFormatV2},
	} {
		t.Run(engine.name, func(t *testing.T) {
			_, ctx := newScriptRepeatTestContext(t)
			run := func(input, want string) {
				t.Helper()
				got, err := engine.fn(ctx, input)
				if err != nil {
					t.Fatalf("format %q: unexpected error: %v", input, err)
				}
				if got != want {
					t.Fatalf("format %q = %q, want %q", input, got, want)
				}
			}

			run(`{$tA = 5}`, "5")
			run(`3#{% $tA = $tA + 1; $tA %}`, "666")
			run(`{$tA}`, "5")
			run(`3#{$tA = $tA + 1; $tA}`, "678")
			run(`{$tA}`, "8")
			run(`3#{% $tA = $tA + 1; $tA %}`, "999")
			run(`{$tA}`, "8")
			run(`2 # { $tA = $tA + 1; $tA }`, "910")
			run(`{$tA}`, "10")
			// 支持 # 与 { 之间的换行，以及 0 次和只执行 1 次。
			run("2#\n{ $tA = $tA + 1; $tA }", "1112")
			run(`0#{% this is invalid @@@ %}`, "")
			run(`0#{this is invalid @@@}`, "")
			run(`1#{$tA = $tA + 1; $tA}`, "13")
			run(`{$tA}`, "13")
		})
	}
}

func TestInlineScriptRepeatOutputOrderAndWhitespace(t *testing.T) {
	for _, engine := range []struct {
		name string
		fn   func(*MsgContext, string) (string, error)
	}{
		{name: "V1", fn: DiceFormatV1},
		{name: "V2", fn: DiceFormatV2},
	} {
		t.Run(engine.name, func(t *testing.T) {
			_, ctx := newScriptRepeatTestContext(t)
			run := func(input, want string) {
				t.Helper()
				got, err := engine.fn(ctx, input)
				if err != nil {
					t.Fatalf("format %q: unexpected error: %v", input, err)
				}
				if got != want {
					t.Fatalf("format %q = %q, want %q", input, got, want)
				}
			}

			run(`{1+2}`, "3")
			run(`#{1+2}`, "#3")
			run(`前{1+2} 3#{% 1+1 %} 后{3+4}`, "前3 222 后7")
			run("第3次 2 #\n{ 2+3 }", "第3次 55")
			run(`2#{$tC = $tC + 1; $tC}-2#{% $tC = $tC + 1; $tC %}=`, "12-33=")
			run(`{$tC}`, "2")
			run(`{"3#{1+1}"}`, "3#{1+1}")
			run("3#{ `x={1+1}` }", "x=2x=2x=2")
		})
	}
}

func TestInlineScriptRepeatV2LocalScope(t *testing.T) {
	_, ctx := newScriptRepeatTestContext(t)
	run := func(input, want string) {
		t.Helper()
		got, err := DiceFormatV2(ctx, input)
		if err != nil {
			t.Fatalf("format %q: unexpected error: %v", input, err)
		}
		if got != want {
			t.Fatalf("format %q = %q, want %q", input, got, want)
		}
	}

	run(`{a = 5; a}`, "5")
	run(`3#{a = a + 1; a}`, "678")
	run(`{a}`, "8")
	run(`3#{% a = a + 1; a %}`, "999")
	run(`{a}`, "8")
}

func TestInlineScriptRepeatLimitAndError(t *testing.T) {
	for _, engine := range []struct {
		name string
		fn   func(*MsgContext, string) (string, error)
	}{
		{name: "V1", fn: DiceFormatV1},
		{name: "V2", fn: DiceFormatV2},
	} {
		t.Run(engine.name, func(t *testing.T) {
			d, ctx := newScriptRepeatTestContext(t)
			oldMax := d.Config.MaxExecuteTime
			d.Config.MaxExecuteTime = 3
			t.Cleanup(func() { d.Config.MaxExecuteTime = oldMax })

			got, err := engine.fn(ctx, `3#{1+1}`)
			if err != nil || got != "222" {
				t.Fatalf("three executions = %q, %v; want %q, nil", got, err, "222")
			}
			for _, input := range []string{`4#{1+1}`, `999999999999999999999999#{1+1}`} {
				gotOverLimit, overLimitErr := engine.fn(ctx, input)
				if overLimitErr != nil || gotOverLimit != inlineScriptRepeatTooManyError {
					t.Fatalf("over-limit %q = %q, %v; want marker, nil", input, gotOverLimit, overLimitErr)
				}
			}

			got, err = engine.fn(ctx, `0#{this is invalid @@@}`)
			if err != nil || got != "" {
				t.Fatalf("zero executions should not evaluate the body: %q, %v", got, err)
			}
			_, err = engine.fn(ctx, `2#{1/0}`)
			if err == nil {
				t.Fatal("an error inside the repeated body should be returned")
			}
		})
	}
}

func TestInlineScriptRepeatViaDiceExprTextBase(t *testing.T) {
	for _, engine := range []struct {
		name  string
		flags RollExtraFlags
	}{
		{name: "V2Only (.text)", flags: RollExtraFlags{V2Only: true}},
		{name: "V1Only (runText)", flags: RollExtraFlags{V1Only: true}},
	} {
		t.Run(engine.name, func(t *testing.T) {
			d, ctx := newScriptRepeatTestContext(t)
			d.Config.MaxExecuteTime = 3
			run := func(input, want string) {
				t.Helper()
				result, _, err := DiceExprTextBase(ctx, input, engine.flags)
				if err != nil {
					t.Fatalf("text format %q: unexpected error: %v", input, err)
				}
				if got := result.ToString(); got != want {
					t.Fatalf("text format %q = %q, want %q", input, got, want)
				}
				if got := result.VMValue.ToString(); got != want {
					t.Fatalf("text result value %q = %q, want %q", input, got, want)
				}
			}

			run(`{1+2}3#{1+1}`, "3222")
			run(`{$a=5}3#{$ta=$ta+1;$ta}`, "5123")
			run(`{$tA = 5}3#{% $tA = $tA + 1; $tA %}`, "5666")
			run(`{$tA}`, "5")
			run(`3#{$tA = $tA + 1; $tA}`, "678")
			run(`{$tA}`, "8")
			run(`0#{% this is invalid @@@ %}`, "")
			run(`4#{1+1}`, inlineScriptRepeatTooManyError)
			_, _, err := DiceExprTextBase(ctx, `2#{1/0}`, engine.flags)
			if err == nil {
				t.Fatal("an error inside the repeated body should be returned")
			}
		})
	}
}

func TestSplitInlineScriptRepeats(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []inlineScriptPart
	}{
		{
			name:  "both forms with surrounding text",
			input: `a3#{x}b2#{%y%}c`,
			want: []inlineScriptPart{
				{text: "a"},
				{repeat: true, count: "3", body: "x"},
				{text: "b"},
				{repeat: true, count: "2", body: "y", independent: true},
				{text: "c"},
			},
		},
		{
			name:  "plain expression and literal string",
			input: `#{1+2}{"3#{1+1}"}`,
			want:  []inlineScriptPart{{text: `#{1+2}{"3#{1+1}"}`}},
		},
		{
			name:  "braces inside strings",
			input: `3#{ {"x": "}"} }尾`,
			want: []inlineScriptPart{
				{repeat: true, count: "3", body: ` {"x": "}"} `},
				{text: "尾"},
			},
		},
		{
			name:  "percent brace inside string",
			input: `3#{% s = "%}" ; s %}`,
			want: []inlineScriptPart{
				{repeat: true, count: "3", body: ` s = "%}" ; s `, independent: true},
			},
		},
		{
			name:  "braces inside backtick interpolation",
			input: "3#{ `a{1+1}b` }尾",
			want: []inlineScriptPart{
				{repeat: true, count: "3", body: " `a{1+1}b` "},
				{text: "尾"},
			},
		},
		{
			name:  "closing brace inside line comment",
			input: "3#{ x = 1 // }\n; x }尾",
			want: []inlineScriptPart{
				{repeat: true, count: "3", body: " x = 1 // }\n; x "},
				{text: "尾"},
			},
		},
		{
			name:  "comment closing marker and whitespace after hash",
			input: "2 #\n{% x = 1 // %}\n; x %}",
			want: []inlineScriptPart{
				{repeat: true, count: "2", body: " x = 1 // %}\n; x ", independent: true},
			},
		},
		{
			name:  "unclosed repeat remains literal",
			input: `a3#{%1+1`,
			want:  []inlineScriptPart{{text: `a3#{%1+1`}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitInlineScriptRepeats(tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("splitInlineScriptRepeats(%q) = %#v, want %#v", tt.input, got, tt.want)
			}
		})
	}
}
