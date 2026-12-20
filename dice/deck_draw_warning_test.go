//nolint:testpackage // Exercise the command path through the real message adapter.
package dice

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestDeckDrawWarningTemplateIsInOtherDrawSettings(t *testing.T) {
	d, _, _, cleanup := newExecuteNewTestDice(t)
	defer cleanup()

	items, ok := d.TextMapRaw["其它"]["抽牌_轮数过多警告"]
	if !ok || len(items) == 0 {
		t.Fatal("missing default 其它:抽牌_轮数过多警告 template")
	}
	text, ok := items[0][0].(string)
	if !ok || text == "" {
		t.Fatalf("invalid default deck draw warning: %#v", items[0])
	}
	help := d.TextMapHelpInfo["其它"]["抽牌_轮数过多警告"]
	if help == nil {
		t.Fatal("missing help entry for 其它:抽牌_轮数过多警告")
	}
	if help.SubType != ".draw" {
		t.Fatalf("warning SubType = %q, want .draw", help.SubType)
	}
	if !slices.Contains(help.Vars, "$t次数") {
		t.Fatalf("warning Vars = %v, want $t次数", help.Vars)
	}
	if help.ExtraText == "" {
		t.Fatal("warning help should explain that .draw and #{DRAW} share the template")
	}
}

func TestDrawCommandUsesCustomDeckDrawLimitWarning(t *testing.T) {
	d, ep, adapter, cleanup := newExecuteNewTestDice(t)
	defer cleanup()
	t.Cleanup(d.CloseDecks)

	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("data", "decks"), 0o755); err != nil {
		t.Fatalf("mkdir data/decks: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join("data", "decks", "draw-warning.json"),
		[]byte(`{"答案":["甲"]}`),
		0o644,
	); err != nil {
		t.Fatalf("write test deck: %v", err)
	}
	DeckReload(d)
	if len(d.DeckListSnapshot()) != 1 {
		t.Fatalf("failed to load .draw warning test deck")
	}

	d.Config.MaxDeckDrawCount = 2
	d.TextMapRaw["其它"]["抽牌_轮数过多警告"] = TextTemplateItemList{
		{"自定义牌堆警告，请求了{$t次数}次", 1},
	}
	d.GenerateTextMap()

	d.ImSession.ExecuteNew(ep, newGroupMsg("QQ-Group:111", "QQ:999", ".draw21#答案"))
	got, ok := adapter.waitForMsg(3 * time.Second)
	if !ok {
		t.Fatal("timeout waiting for the custom .draw warning")
	}
	const want = "自定义牌堆警告，请求了21次"
	if got != want {
		t.Fatalf(".draw over-limit reply = %q, want %q", got, want)
	}
}
