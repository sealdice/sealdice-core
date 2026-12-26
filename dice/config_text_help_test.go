package dice //nolint:testpackage

import (
	"slices"
	"testing"
)

func TestSetupTextHelpInfoVarsUseOrigin(t *testing.T) {
	const category = "COC"
	const filename = "configs/text-template.yaml"
	const plain = "判定_成功_普通"
	const required = "判定_必须_困难_成功"
	const explicit = "检定"

	defaults := TextTemplateWithWeightDict{
		category: {
			plain:    {{"成功", 1}},
			required: {{"成功{$t附加判定结果}{$t附加判定结果}", 1}},
			explicit: {{"{$t玩家}的检定", 1}},
		},
	}
	d := &Dice{TextMapRaw: TextTemplateWithWeightDict{}}
	help := TextTemplateWithHelpDict{
		category: {
			plain:    {},
			required: {},
			explicit: {Vars: []string{"$t玩家", "$t结果文本"}},
		},
	}
	check := func(stage string) {
		t.Helper()
		want := map[string][]string{
			plain:    nil,
			required: {"$t附加判定结果"},
			explicit: {"$t玩家", "$t结果文本"},
		}
		for key, vars := range want {
			if got := help[category][key].Vars; !slices.Equal(got, vars) {
				t.Errorf("%s %s: Vars = %v, want %v", stage, key, got, vars)
			}
		}
	}

	SetupTextHelpInfo(d, help, defaults, filename)
	check("initial defaults")

	// 保存修改后的文案，不能把新增的变量当成原始文案支持的变量。
	edited := TextTemplateWithWeightDict{
		category: {
			plain:    {{"成功{$t附加判定结果}", 1}},
			required: {{"成功{$t其他变量}", 1}},
			explicit: {{"{$t其他变量}", 1}},
		},
	}
	SetupTextHelpInfo(d, help, edited, filename)
	check("after edit")
	if !help[category][plain].Modified {
		t.Error("edited text should be marked modified")
	}

	SetupTextHelpInfo(d, help, defaults, filename)
	check("after reset")
	if help[category][plain].Modified {
		t.Error("restored text should not be marked modified")
	}
}
