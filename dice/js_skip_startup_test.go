package dice //nolint:testpackage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"sealdice-core/dice/service"
	"sealdice-core/model"
)

func newStartupSkipTestDice(t *testing.T, skipOnStartup bool) *Dice {
	t.Helper()
	t.Chdir(t.TempDir())
	d := newJSInitTestDice(t)
	d.Parent = &DiceManager{Dice: d}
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

	// 启动前在数据库中预置已开启 good-startup-ext 的群组记录，验证 --skip-js 下 loadGroups 不会丢失偏好。
	dbOperator, err := newMockDatabaseOperator(filepath.Join(d.BaseConfig.DataDir, "data.db"))
	if err != nil {
		t.Fatalf("open mock db: %v", err)
	}
	t.Cleanup(dbOperator.Close)
	if err := dbOperator.db.AutoMigrate(&model.GroupInfo{}); err != nil {
		t.Fatalf("automigrate group_info: %v", err)
	}
	seededGroupJSON := []byte(`{"groupId":"QQ-Group:10001","activatedExtList":[{"name":"good-startup-ext","version":"1.0.0"}]}`)
	if err := service.GroupInfoSave(dbOperator, "QQ-Group:10001", 1, seededGroupJSON); err != nil {
		t.Fatalf("seed group_info: %v", err)
	}
	d.DBOperator = dbOperator

	// 启动路径在存在死循环脚本时应立即完成，不启动 EventLoop。
	d.initJsRuntimeForStartup()
	d.loadJsScriptsForStartup()
	d.loadGroups()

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

	// 验证从数据库 loadGroups 加载的群组扩展偏好在 --skip-js 期间保留占位、不会被丢弃。
	group, ok := d.ImSession.ServiceAtNew.Load("QQ-Group:10001")
	if !ok || group == nil {
		t.Fatal("expected seeded group QQ-Group:10001 loaded by loadGroups")
	}
	activatedWhileSkipped := group.GetActivatedExtList(d)
	foundPlaceholder := false
	for _, ext := range activatedWhileSkipped {
		if ext != nil && ext.Name == "good-startup-ext" {
			foundPlaceholder = true
			break
		}
	}
	if !foundPlaceholder {
		t.Fatalf("expected good-startup-ext preserved during startup skip, got %+v", activatedWhileSkipped)
	}
	marshaledWhileSkipped, err := json.Marshal(group)
	if err != nil {
		t.Fatalf("marshal group while skipped: %v", err)
	}
	if !strings.Contains(string(marshaledWhileSkipped), `"name":"good-startup-ext"`) {
		t.Fatalf("expected persisted group JSON to retain good-startup-ext, got %s", string(marshaledWhileSkipped))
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

	// 重载后下一次群消息同步应将占位条目重新解析为真实的 JS 扩展 wrapper。
	group.SyncExtensionsOnMessage(d)
	wrapper, ok := d.ExtRegistry.Load("good-startup-ext")
	if !ok || wrapper == nil {
		t.Fatal("expected good-startup-ext wrapper registered in ExtRegistry")
	}
	rebound := false
	for _, ext := range group.GetActivatedExtListRaw() {
		if ext == wrapper {
			rebound = true
			break
		}
	}
	if !rebound {
		t.Fatal("expected good-startup-ext placeholder re-bound to live wrapper after JsReload")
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

func TestJsInitDoesNotClearStartupSkippedPrematurely(t *testing.T) {
	d := newStartupSkipTestDice(t, true)
	d.ApplyJsStartupSkip()
	if !d.IsJsStartupSkipped() {
		t.Fatal("expected startupSkipped=true after ApplyJsStartupSkip")
	}

	d.JsInit()
	if !d.IsJsStartupSkipped() {
		t.Fatal("expected JsInit alone not to clear startupSkipped before scripts load")
	}

	d.JsShutdown()
	if d.IsJsStartupSkipped() {
		t.Fatal("expected JsShutdown to clear startupSkipped")
	}
}

func TestJsScriptListSnapshotClonesSlices(t *testing.T) {
	d := newStartupSkipTestDice(t, true)
	d.jsScriptListMu.Lock()
	d.JsScriptList = []*JsScriptInfo{
		{
			Name:       "CloneTarget",
			Filename:   "./scripts/clone.js",
			Grant:      []string{"net"},
			UpdateUrls: []string{"https://example.com/a.js"},
			Depends:    []JsScriptDepends{{Author: "A", Name: "B", RawKey: "A:B"}},
		},
	}
	d.jsScriptListMu.Unlock()

	snap, _ := d.JsScriptListSnapshot()
	if len(snap) != 1 {
		t.Fatalf("expected 1 script in snapshot, got %d", len(snap))
	}
	snap[0].Grant[0] = "mutated"
	snap[0].UpdateUrls[0] = "https://mutated.example/b.js"
	snap[0].Depends[0].Name = "Mutated"

	found := d.JsFindScriptByFilename("./scripts/clone.js")
	if found == nil {
		t.Fatal("expected script found by filename")
	}
	if found.Grant[0] != "net" || found.UpdateUrls[0] != "https://example.com/a.js" || found.Depends[0].Name != "B" {
		t.Fatalf("expected snapshot slice mutation not to affect stored metadata, got %+v", found)
	}
}

func TestDisabledJsScriptsConcurrentWithDiscovery(t *testing.T) {
	d := newStartupSkipTestDice(t, true)
	scriptPath := filepath.Join(d.BaseConfig.DataDir, "scripts", "race_target.js")
	if err := os.WriteFile(scriptPath, []byte(`// ==UserScript==
// @name RaceTarget
// @author Alice
// @version 1.0.0
// ==/UserScript==
`), 0o644); err != nil {
		t.Fatalf("write race_target.js: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 25 {
			JsDisable(d, "RaceTarget")
			JsEnable(d, "RaceTarget")
		}
	}()
	go func() {
		defer wg.Done()
		for range 25 {
			d.JsDiscoverScriptsOnly()
		}
	}()
	go func() {
		defer wg.Done()
		for range 25 {
			_, _ = d.JsScriptListSnapshot()
			_ = d.JsFindScriptByFilename(scriptPath)
		}
	}()
	wg.Wait()
}

func TestDisabledJsScriptsConcurrentToggleAndSave(t *testing.T) {
	d := newStartupSkipTestDice(t, true)
	scriptPath := filepath.Join(d.BaseConfig.DataDir, "scripts", "save_race.js")
	if err := os.WriteFile(scriptPath, []byte(`// ==UserScript==
// @name SaveRaceTarget
// @author Alice
// @version 1.0.0
// ==/UserScript==
`), 0o644); err != nil {
		t.Fatalf("write save_race.js: %v", err)
	}
	d.JsDiscoverScriptsOnly()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 30 {
			name := "SaveRaceTarget_" + strconv.Itoa(i%5)
			JsDisable(d, name)
			JsEnable(d, name)
		}
	}()
	go func() {
		defer wg.Done()
		for range 30 {
			snap := d.disabledJsScriptsSnapshot()
			if _, marshalErr := yaml.Marshal(snap); marshalErr != nil {
				t.Errorf("yaml.Marshal(disabledJsScriptsSnapshot) failed: %v", marshalErr)
			}
		}
	}()
	wg.Wait()
}

func TestTsScriptNeedCompiledConcurrentSnapshot(t *testing.T) {
	d := newStartupSkipTestDice(t, false)
	tsPath := filepath.Join(d.BaseConfig.DataDir, "scripts", "sample.ts")
	if err := os.WriteFile(tsPath, []byte(`// ==UserScript==
// @name SampleTS
// @author Alice
// @version 1.0.0
// ==/UserScript==
const x: number = 1 + 2;
`), 0o644); err != nil {
		t.Fatalf("write sample.ts: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 3 {
			d.JsReload()
		}
	}()
	go func() {
		defer wg.Done()
		for range 40 {
			_, _ = d.JsScriptListSnapshot()
		}
	}()
	wg.Wait()

	d.jsScriptListMu.RLock()
	foundCompiled := false
	for _, info := range d.JsScriptList {
		if info != nil && info.Name == "SampleTS" && info.needCompiled {
			foundCompiled = true
		}
	}
	d.jsScriptListMu.RUnlock()
	if !foundCompiled {
		t.Fatal("expected SampleTS to have needCompiled=true set before publication")
	}
}

func TestTryJsReloadSerializesWithDirectJsReload(t *testing.T) {
	d := newStartupSkipTestDice(t, true)
	d.ApplyJsStartupSkip()

	// 模拟已有重载正在持有 JsReloadLock：TryJsReload 必须立即返回 false，且不提前清除 startupSkipped。
	d.JsReloadLock.Lock()
	if d.TryJsReload() {
		d.JsReloadLock.Unlock()
		t.Fatal("expected TryJsReload to return false while JsReloadLock is held")
	}
	if !d.IsJsStartupSkipped() {
		d.JsReloadLock.Unlock()
		t.Fatal("expected startupSkipped preserved while reload lock is held")
	}
	d.JsReloadLock.Unlock()

	if !d.TryJsReload() {
		t.Fatal("expected TryJsReload to succeed once JsReloadLock is released")
	}
	if d.IsJsStartupSkipped() {
		t.Fatal("expected startupSkipped cleared after TryJsReload completes")
	}

	// 验证并发直接调用 JsReload 串行化完成且无竞态。
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			d.JsReload()
		}()
	}
	wg.Wait()
}
