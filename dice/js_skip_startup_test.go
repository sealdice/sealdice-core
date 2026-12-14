package dice //nolint:testpackage

import (
	"os"
	"path/filepath"
	"testing"
)

func newStartupSkipTestDice(t *testing.T, skipOnStartup bool) *Dice {
	t.Helper()
	t.Chdir(t.TempDir())
	d := newJSInitTestDice(t)
	d.SkipJSOnStartup = skipOnStartup
	d.Config = NewConfig(nil)
	d.Config.JsEnable = true
	d.Config.DisabledJsScripts = map[string]bool{
		"PreDisabled": true,
	}
	d.ExtRegistry = new(SyncMap[string, *ExtInfo])
	d.JsExtRegistry = new(SyncMap[string, *ExtInfo])
	d.GameSystemMap = new(SyncMap[string, *GameSystemTemplate])
	d.ConfigManager = NewConfigManager(filepath.Join(d.BaseConfig.DataDir, "configs", "plugin-configs.json"))
	if err := os.MkdirAll(filepath.Join(d.BaseConfig.DataDir, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir scripts: %v", err)
	}
	return d
}

func TestSkipJSOnStartupDiscoversScriptsWithoutExecutingAndPreservesConfig(t *testing.T) {
	d := newStartupSkipTestDice(t, true)

	hangPath := filepath.Join(d.BaseConfig.DataDir, "scripts", "hang.js")
	if err := os.WriteFile(hangPath, []byte(`// ==UserScript==
// @name HangStartup
// @author Alice
// @version 1.0.0
// ==/UserScript==
while (true) {}
`), 0o644); err != nil {
		t.Fatalf("write hang.js: %v", err)
	}
	okPath := filepath.Join(d.BaseConfig.DataDir, "scripts", "ok.js")
	if err := os.WriteFile(okPath, []byte(`// ==UserScript==
// @name GoodStartup
// @author Bob
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('good-startup-ext', 'Bob', '1.0.0');
seal.ext.register(ext);
`), 0o644); err != nil {
		t.Fatalf("write ok.js: %v", err)
	}
	disabledPath := filepath.Join(d.BaseConfig.DataDir, "scripts", "pre_disabled.js")
	if err := os.WriteFile(disabledPath, []byte(`// ==UserScript==
// @name PreDisabled
// @author Carol
// @version 1.0.0
// ==/UserScript==
while (true) {}
`), 0o644); err != nil {
		t.Fatalf("write pre_disabled.js: %v", err)
	}

	// 启动路径在存在死循环脚本时应立即完成，不启动 EventLoop。
	d.initJsRuntimeForStartup()
	d.loadJsScriptsForStartup()

	if !d.IsJsStartupSkipped() {
		t.Fatal("expected IsJsStartupSkipped() to be true")
	}
	if d.ExtLoopManager == nil || d.ExtLoopManager.GetWebLoop() != nil {
		t.Fatal("expected no EventLoop started when --skip-js is active")
	}
	if d.JsScriptCron != nil {
		t.Fatal("expected no JsScriptCron started when --skip-js is active")
	}
	// 原有配置必须原样保留。
	if !d.Config.JsEnable {
		t.Fatal("expected Config.JsEnable preserved as true")
	}
	if !d.Config.DisabledJsScripts["PreDisabled"] || d.Config.DisabledJsScripts["HangStartup"] {
		t.Fatalf("unexpected DisabledJsScripts: %+v", d.Config.DisabledJsScripts)
	}

	// 应发现全部脚本供管理页查看、禁用或删除。
	scripts, _ := d.JsScriptListSnapshot()
	if len(scripts) != 3 {
		t.Fatalf("expected 3 discovered scripts, got %d", len(scripts))
	}
	enableByName := make(map[string]bool)
	for _, s := range scripts {
		enableByName[s.Name] = s.Enable
	}
	if !enableByName["HangStartup"] || !enableByName["GoodStartup"] || enableByName["PreDisabled"] {
		t.Fatalf("unexpected discovered enable states: %+v", enableByName)
	}

	// 验证群组已有扩展偏好在未加载 JS 扩展时不会丢失。
	group := &GroupInfo{GroupID: "QQ-Group:10001"}
	group.SetActivatedExtList([]*ExtInfo{{Name: "good-startup-ext", IsJsExt: true}}, d)
	if len(group.GetActivatedExtList(d)) == 0 {
		t.Fatal("expected existing group extension preference preserved while JS is skipped")
	}

	// 骰主在管理页手动禁用问题脚本并执行重载，应恢复正常 JS 运行环境并清除跳过标记。
	JsDisable(d, "HangStartup")
	d.JsReload()

	if d.IsJsStartupSkipped() {
		t.Fatal("expected IsJsStartupSkipped() cleared after manual JsReload")
	}
	if d.ExtLoopManager.GetWebLoop() == nil {
		t.Fatal("expected EventLoop active after manual JsReload")
	}
	if !d.JsExtRegistry.Exists("good-startup-ext") {
		t.Fatal("expected good-startup-ext registered after manual JsReload")
	}
	if !d.Config.DisabledJsScripts["HangStartup"] {
		t.Fatal("expected HangStartup persisted in DisabledJsScripts after explicit JsDisable")
	}
}

func TestSkipJSOnStartupIsOneShotAndResumesNormalBootWithoutFlag(t *testing.T) {
	d1 := newStartupSkipTestDice(t, true)
	okPath := filepath.Join(d1.BaseConfig.DataDir, "scripts", "normal.js")
	if err := os.WriteFile(okPath, []byte(`// ==UserScript==
// @name NormalPlugin
// @author Alice
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('normal-ext', 'Alice', '1.0.0');
seal.ext.register(ext);
`), 0o644); err != nil {
		t.Fatalf("write normal.js: %v", err)
	}

	d1.initJsRuntimeForStartup()
	d1.loadJsScriptsForStartup()
	if !d1.IsJsStartupSkipped() || d1.JsExtRegistry.Exists("normal-ext") {
		t.Fatal("expected first boot with --skip-js to skip executing normal.js")
	}

	// 模拟下一次不携带 --skip-js 启动（复用同一 DataDir 与 JsEnable=true 配置）。
	d2 := newJSInitTestDice(t)
	d2.BaseConfig.DataDir = d1.BaseConfig.DataDir
	d2.SkipJSOnStartup = false
	d2.Config = NewConfig(nil)
	d2.Config.JsEnable = d1.Config.JsEnable
	d2.Config.DisabledJsScripts = map[string]bool{}
	d2.ExtRegistry = new(SyncMap[string, *ExtInfo])
	d2.JsExtRegistry = new(SyncMap[string, *ExtInfo])
	d2.GameSystemMap = new(SyncMap[string, *GameSystemTemplate])

	d2.initJsRuntimeForStartup()
	d2.loadJsScriptsForStartup()
	if d2.IsJsStartupSkipped() {
		t.Fatal("expected normal boot without --skip-js not marked skipped")
	}
	if !d2.JsExtRegistry.Exists("normal-ext") {
		t.Fatal("expected normal-ext automatically loaded on normal boot without --skip-js")
	}
}

func TestSkipJSOnStartupWhenJsAlreadyDisabledKeepsDisabled(t *testing.T) {
	d := newStartupSkipTestDice(t, true)
	d.Config.JsEnable = false

	d.initJsRuntimeForStartup()
	d.loadJsScriptsForStartup()

	if d.IsJsStartupSkipped() {
		t.Fatal("expected IsJsStartupSkipped() false when JsEnable is already false")
	}
	if d.Config.JsEnable {
		t.Fatal("expected JsEnable to remain false")
	}
}

func TestDiceManagerPropagatesSkipJSOnStartupToDice(t *testing.T) {
	dm := &DiceManager{SkipJSOnStartup: true}
	dm.TryCreateDefault()
	if dm.Dice == nil || !dm.Dice.SkipJSOnStartup {
		t.Fatal("expected TryCreateDefault to propagate SkipJSOnStartup to Dice")
	}
}
