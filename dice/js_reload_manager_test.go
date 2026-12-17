package dice //nolint:testpackage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/dop251/goja_nodejs/require"
)

func newJSReloadTestDice(t *testing.T) *Dice {
	t.Helper()
	d := newJSInitTestDice(t)
	d.Config = NewConfig(nil)
	d.Config.JsEnable = true
	d.Config.DisabledJsScripts = make(map[string]bool)
	d.ExtRegistry = new(SyncMap[string, *ExtInfo])
	d.JsExtRegistry = new(SyncMap[string, *ExtInfo])
	d.GameSystemMap = new(SyncMap[string, *GameSystemTemplate])
	d.ConfigManager = NewConfigManager(filepath.Join(d.BaseConfig.DataDir, "configs", "plugin-configs.json"))
	if err := os.MkdirAll(filepath.Join(d.BaseConfig.DataDir, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir scripts: %v", err)
	}
	return d
}

func writeTestJSScript(t *testing.T, d *Dice, filename string, content string) string {
	t.Helper()
	p := filepath.Join(d.BaseConfig.DataDir, "scripts", filename)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write script %s: %v", filename, err)
	}
	return p
}

func waitForReloadStatus(t *testing.T, d *Dice, desc string, pred func(JsReloadSnapshot) bool) JsReloadSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := d.GetJsReloadStatus()
		if pred(snap) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for reload status (%s); last=%+v", desc, d.GetJsReloadStatus())
	return JsReloadSnapshot{}
}

func TestJsReloadManualInterruptStopsInfiniteLoopAndCleansResources(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	writeTestJSScript(t, d, "01_good.js", `// ==UserScript==
// @name GoodPlugin
// @author Alice
// @version 1.0.0
// ==/UserScript==
globalThis.leakedFromInterruptedRound = 'yes';
let ext = seal.ext.find('good-ext');
if (!ext) {
  ext = seal.ext.new('good-ext', 'Alice', '1.0.0');
  seal.ext.register(ext);
}
seal.ext.registerTask(ext, 'cron', '*/5 * * * *', function() {}, '', 'test', '');
`)

	writeTestJSScript(t, d, "02_hang.js", `// ==UserScript==
// @name HangPlugin
// @author Bob
// @version 1.0.0
// @depends Alice:GoodPlugin:>=1.0.0
// ==/UserScript==
try {
  while (true) {}
} catch (e) {
  // Goja InterruptedError 不可被 JS catch 吞掉
}
`)

	writeTestJSScript(t, d, "03_after.js", `// ==UserScript==
// @name AfterPlugin
// @author Carol
// @version 1.0.0
// @depends Bob:HangPlugin:>=1.0.0
// ==/UserScript==
let ext = seal.ext.find('after-ext');
if (!ext) {
  ext = seal.ext.new('after-ext', 'Carol', '1.0.0');
  seal.ext.register(ext);
}
`)

	type reloadOutcome struct {
		res JsReloadResult
		err error
	}
	doneCh := make(chan reloadOutcome, 1)
	go func() {
		res, err := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true})
		doneCh <- reloadOutcome{res: res, err: err}
	}()

	// 确认状态查询独立于 JsReloadLock，能实时看到卡在 02_hang.js。
	loadingSnap := waitForReloadStatus(t, d, "loading 02_hang.js", func(s JsReloadSnapshot) bool {
		return s.State == JsReloadStateLoading &&
			s.CurrentScript != nil &&
			s.CurrentScript.DisplayFile == "02_hang.js"
	})
	if loadingSnap.TotalScripts != 3 || loadingSnap.CurrentIndex != 2 {
		t.Fatalf("unexpected progress: total=%d current=%d", loadingSnap.TotalScripts, loadingSnap.CurrentIndex)
	}

	// 验证并发重复重载被拒绝。
	if _, busyErr := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true}); !errors.Is(busyErr, ErrJsReloadInProgress) {
		t.Fatalf("expected ErrJsReloadInProgress, got %v", busyErr)
	}

	// 验证错误/过期绑定信息不会误伤当前插件。
	if _, _, mismatchErr := d.JsInterruptReload(JsInterruptRequest{
		OpID:        loadingSnap.OpID,
		ExecID:      "stale-exec-id",
		LoopVersion: loadingSnap.LoopVersion,
	}); !errors.Is(mismatchErr, ErrJsReloadInterruptMismatch) {
		t.Fatalf("expected ErrJsReloadInterruptMismatch for stale execId, got %v", mismatchErr)
	}
	if _, _, mismatchErr := d.JsInterruptReload(JsInterruptRequest{
		OpID:        loadingSnap.OpID,
		ExecID:      loadingSnap.CurrentScript.ExecID,
		LoopVersion: loadingSnap.LoopVersion + 99,
	}); !errors.Is(mismatchErr, ErrJsReloadInterruptMismatch) {
		t.Fatalf("expected ErrJsReloadInterruptMismatch for wrong loopVersion, got %v", mismatchErr)
	}

	// 发送绑定三元组的有效中断信号。
	intrSnap, already, err := d.JsInterruptReload(JsInterruptRequest{
		OpID:        loadingSnap.OpID,
		ExecID:      loadingSnap.CurrentScript.ExecID,
		LoopVersion: loadingSnap.LoopVersion,
	})
	if err != nil {
		t.Fatalf("JsInterruptReload failed: %v", err)
	}
	if already {
		t.Fatalf("expected first interrupt request not marked alreadyRequested")
	}
	if intrSnap.State != JsReloadStateInterrupting && intrSnap.State != JsReloadStateInterrupted {
		t.Fatalf("unexpected state after interrupt request: %s", intrSnap.State)
	}

	select {
	case out := <-doneCh:
		if out.err != nil {
			t.Fatalf("JsReloadWithOptions returned error: %v", out.err)
		}
		if !out.res.Interrupted || out.res.State != JsReloadStateInterrupted {
			t.Fatalf("expected interrupted result, got %+v", out.res)
		}
		if out.res.InterruptedScript == nil || out.res.InterruptedScript.DisplayFile != "02_hang.js" {
			t.Fatalf("expected interrupted script 02_hang.js, got %+v", out.res.InterruptedScript)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for interrupted reload to exit")
	}

	finalSnap := d.GetJsReloadStatus()
	if finalSnap.State != JsReloadStateInterrupted || finalSnap.RuntimeActive {
		t.Fatalf("unexpected final status: %+v", finalSnap)
	}
	if d.ExtLoopManager.GetWebLoop() != nil {
		t.Fatal("expected EventLoop to be terminated and cleared after interrupt")
	}
	if d.JsScriptCron != nil {
		t.Fatal("expected JsScriptCron to be stopped and cleared after interrupt")
	}
	if d.JsExtRegistry.Len() != 0 {
		t.Fatalf("expected JsExtRegistry empty after interrupt, got %d", d.JsExtRegistry.Len())
	}
	// wrapper 应保留以维护群组扩展偏好，且不标记删除。
	wrapper, ok := d.ExtRegistry.Load("good-ext")
	if !ok || wrapper == nil || !wrapper.IsWrapper || wrapper.IsDeleted {
		t.Fatalf("expected wrapper for good-ext preserved and not deleted, got %+v", wrapper)
	}
	// 原有持久化配置不应被修改。
	if !d.Config.JsEnable {
		t.Fatal("expected JsEnable config preserved as true")
	}
	if len(d.Config.DisabledJsScripts) != 0 {
		t.Fatalf("expected DisabledJsScripts untouched, got %+v", d.Config.DisabledJsScripts)
	}
	// 已发现脚本列表应保留，且中断脚本不被写入 ErrText 以免锁死禁用开关。
	scripts, _ := d.JsScriptListSnapshot()
	if len(scripts) != 3 {
		t.Fatalf("expected 3 discovered scripts preserved, got %d", len(scripts))
	}
	for _, s := range scripts {
		if s.Name == "HangPlugin" && s.ErrText != "" {
			t.Fatalf("expected interrupted script ErrText empty so switch stays usable, got %q", s.ErrText)
		}
	}
}

func TestJsReloadInterruptDuringNativeBlockingCallWaitsUntilReturn(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	reg := new(require.Registry)
	loop := eventloop.NewEventLoop(eventloop.EnableConsole(false), eventloop.WithRegistry(reg))
	t.Cleanup(func() { loop.Terminate() })

	enteredNative := make(chan struct{})
	releaseNative := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseNative) })
	}
	// LIFO 顺序注册在 loop.Terminate() 之后，确保提前 t.Fatal 时先解除原生阻塞再终止循环，不卡死。
	t.Cleanup(release)
	var reqMod *require.RequireModule
	loop.Run(func(vm *goja.Runtime) {
		reqMod = reg.Enable(vm)
		_ = vm.Set("__blockNative", func() {
			close(enteredNative)
			<-releaseNative
		})
	})
	go loop.StartInForeground()

	scriptPath := writeTestJSScript(t, d, "native_block.js", `
__blockNative();
let x = 1;
`)
	jsInfo := &JsScriptInfo{
		Name:     "NativeBlock",
		Author:   "Tester",
		Filename: scriptPath,
		Enable:   true,
	}

	mgr := d.getJsReloadManager()
	opID := mgr.BeginOperation("test-native")
	const loopVer int64 = 7
	mgr.SetLoopVersion(opID, loopVer)
	mgr.SetPlan(opID, 1, nil)
	execID := mgr.NextExecID(opID)

	outcomeCh := make(chan jsScriptExecOutcome, 1)
	go func() {
		outcomeCh <- d.jsExecScriptManaged(mgr, opID, execID, loop, reqMod, loopVer, 1, jsInfo, scriptPath)
	}()

	select {
	case <-enteredNative:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting to enter native blocking call")
	}

	snap, already, err := d.JsInterruptReload(JsInterruptRequest{
		OpID:        opID,
		ExecID:      execID,
		LoopVersion: loopVer,
	})
	if err != nil || already {
		t.Fatalf("JsInterruptReload unexpected result: already=%v err=%v", already, err)
	}
	if snap.State != JsReloadStateInterrupting || !snap.InterruptRequested {
		t.Fatalf("expected Interrupting state while native call is blocked, got %+v", snap)
	}
	if !strings.Contains(snap.Message, "等待当前操作返回") {
		t.Fatalf("expected waiting-for-return message, got %q", snap.Message)
	}

	// 阻塞未返回前，执行不应提前结束，状态应持续停留在 Interrupting。
	select {
	case out := <-outcomeCh:
		t.Fatalf("expected script execution to wait for native return, got %+v", out)
	case <-time.After(80 * time.Millisecond):
	}
	if cur := d.GetJsReloadStatus(); cur.State != JsReloadStateInterrupting {
		t.Fatalf("expected state to remain Interrupting before native return, got %s", cur.State)
	}

	// 释放原生阻塞后，解释器立即感知中断并退出。
	release()
	select {
	case out := <-outcomeCh:
		if !out.wasInterrupted {
			t.Fatalf("expected outcome marked interrupted after native return, got %+v", out)
		}
		var intrErr *goja.InterruptedError
		if !errors.As(out.err, &intrErr) || intrErr.Value() != out.token {
			t.Fatalf("expected goja.InterruptedError with matching token, got %v", out.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for script to unwind after native return")
	}
}

func TestJsReloadRecoverSkipScriptSkipsDependentsAndUsesFreshVM(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	writeTestJSScript(t, d, "a_base.js", `// ==UserScript==
// @name BasePlugin
// @author Alice
// @version 1.0.0
// ==/UserScript==
globalThis.round1Leak = 'dirty';
while (true) {}
`)
	writeTestJSScript(t, d, "b_dep.js", `// ==UserScript==
// @name DepPlugin
// @author Bob
// @version 1.0.0
// @depends Alice:BasePlugin:>=1.0.0
// ==/UserScript==
let ext = seal.ext.new('dep-ext', 'Bob', '1.0.0');
seal.ext.register(ext);
`)
	writeTestJSScript(t, d, "c_trans.js", `// ==UserScript==
// @name TransPlugin
// @author Carol
// @version 1.0.0
// @depends Bob:DepPlugin:>=1.0.0
// ==/UserScript==
let ext = seal.ext.new('trans-ext', 'Carol', '1.0.0');
seal.ext.register(ext);
`)
	writeTestJSScript(t, d, "d_ok.js", `// ==UserScript==
// @name OkPlugin
// @author Dave
// @version 1.0.0
// ==/UserScript==
if (typeof globalThis.round1Leak !== 'undefined') {
  throw new Error('stale global state leaked across reload');
}
let ext = seal.ext.new('ok-ext', 'Dave', '1.0.0');
seal.ext.register(ext);
`)

	doneCh := make(chan JsReloadResult, 1)
	go func() {
		res, _ := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true})
		doneCh <- res
	}()

	snap := waitForReloadStatus(t, d, "loading a_base.js", func(s JsReloadSnapshot) bool {
		return s.State == JsReloadStateLoading && s.CurrentScript != nil && s.CurrentScript.DisplayFile == "a_base.js"
	})
	if _, _, err := d.JsInterruptReload(JsInterruptRequest{
		OpID:        snap.OpID,
		ExecID:      snap.CurrentScript.ExecID,
		LoopVersion: snap.LoopVersion,
	}); err != nil {
		t.Fatalf("interrupt failed: %v", err)
	}
	res1 := <-doneCh
	if !res1.Interrupted {
		t.Fatalf("expected interrupted reload, got %+v", res1)
	}

	// 选择“跳过该脚本重新加载”：应同步跳过 DepPlugin 与 TransPlugin，且不改 DisabledJsScripts。
	recRes, recSnap, err := d.JsRecoverReload(JsReloadRecoverModeSkipScript, nil)
	if err != nil {
		t.Fatalf("JsRecoverReload(skip_script) failed: %v", err)
	}
	if recRes.Interrupted || recRes.State != JsReloadStateCompleted || !recSnap.RuntimeActive {
		t.Fatalf("expected completed recovery, res=%+v snap=%+v", recRes, recSnap)
	}
	if len(recRes.SkippedScripts) != 3 {
		t.Fatalf("expected 3 skipped scripts (base + dep + trans), got %+v", recRes.SkippedScripts)
	}
	if !d.JsExtRegistry.Exists("ok-ext") {
		t.Fatal("expected ok-ext loaded in fresh VM")
	}
	if d.JsExtRegistry.Exists("dep-ext") || d.JsExtRegistry.Exists("trans-ext") {
		t.Fatal("expected dependent extensions skipped")
	}
	if len(d.Config.DisabledJsScripts) != 0 {
		t.Fatalf("expected DisabledJsScripts unchanged after one-shot skip, got %+v", d.Config.DisabledJsScripts)
	}
}

func TestJsReloadRecoverKeepStoppedAndReloadAll(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	hangPath := writeTestJSScript(t, d, "hang.js", `// ==UserScript==
// @name HangOnce
// @author Alice
// @version 1.0.0
// ==/UserScript==
while (true) {}
`)

	doneCh := make(chan JsReloadResult, 1)
	go func() {
		res, _ := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true})
		doneCh <- res
	}()

	snap := waitForReloadStatus(t, d, "loading hang.js", func(s JsReloadSnapshot) bool {
		return s.State == JsReloadStateLoading && s.CurrentScript != nil && s.CurrentScript.DisplayFile == "hang.js"
	})
	if _, _, err := d.JsInterruptReload(JsInterruptRequest{
		OpID:        snap.OpID,
		ExecID:      snap.CurrentScript.ExecID,
		LoopVersion: snap.LoopVersion,
	}); err != nil {
		t.Fatalf("interrupt failed: %v", err)
	}
	<-doneCh

	keepRes, keepSnap, err := d.JsRecoverReload(JsReloadRecoverModeKeepStopped, nil)
	if err != nil {
		t.Fatalf("keep_stopped failed: %v", err)
	}
	if !keepSnap.KeepStopped || keepSnap.RuntimeActive || keepRes.State != JsReloadStateInterrupted {
		t.Fatalf("unexpected keep_stopped state: res=%+v snap=%+v", keepRes, keepSnap)
	}

	// 修复脚本后执行“重新加载全部”。
	if writeErr := os.WriteFile(hangPath, []byte(`// ==UserScript==
// @name HangOnce
// @author Alice
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('fixed-ext', 'Alice', '1.0.0');
seal.ext.register(ext);
`), 0o644); writeErr != nil {
		t.Fatalf("rewrite hang.js: %v", writeErr)
	}

	allRes, allSnap, err := d.JsRecoverReload(JsReloadRecoverModeReloadAll, nil)
	if err != nil {
		t.Fatalf("reload_all failed: %v", err)
	}
	if allRes.Interrupted || allSnap.State != JsReloadStateCompleted || !allSnap.RuntimeActive || allSnap.KeepStopped {
		t.Fatalf("unexpected reload_all state: res=%+v snap=%+v", allRes, allSnap)
	}
	if !d.JsExtRegistry.Exists("fixed-ext") {
		t.Fatal("expected fixed-ext registered after reload_all")
	}
}

func TestJsReloadDistinguishesSyntaxAndRuntimeErrorsFromInterrupt(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	writeTestJSScript(t, d, "01_syntax.js", `// ==UserScript==
// @name SyntaxBad
// @author Alice
// @version 1.0.0
// ==/UserScript==
function ( {
`)
	writeTestJSScript(t, d, "02_throw.js", `// ==UserScript==
// @name RuntimeBad
// @author Bob
// @version 1.0.0
// ==/UserScript==
throw new Error('boom from plugin');
`)
	writeTestJSScript(t, d, "03_ok.js", `// ==UserScript==
// @name GoodAfterErrors
// @author Carol
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('ok-after-errors', 'Carol', '1.0.0');
seal.ext.register(ext);
`)

	res, err := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true})
	if err != nil {
		t.Fatalf("JsReloadWithOptions error: %v", err)
	}
	if res.Interrupted || res.State != JsReloadStateCompleted {
		t.Fatalf("syntax/runtime errors must not mark reload interrupted, got %+v", res)
	}
	if !d.JsExtRegistry.Exists("ok-after-errors") {
		t.Fatal("expected subsequent valid script to load despite earlier syntax/runtime errors")
	}

	scripts, _ := d.JsScriptListSnapshot()
	errByName := make(map[string]string)
	for _, s := range scripts {
		errByName[s.Name] = s.ErrText
	}
	if errByName["SyntaxBad"] == "" || errByName["RuntimeBad"] == "" {
		t.Fatalf("expected error text recorded on bad scripts, got %+v", errByName)
	}
	if errByName["GoodAfterErrors"] != "" {
		t.Fatalf("expected no error on GoodAfterErrors, got %q", errByName["GoodAfterErrors"])
	}
}

func TestJsReloadPrevJsEnableFalseRestoredOnInterrupt(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)
	d.Config.JsEnable = false

	writeTestJSScript(t, d, "hang.js", `// ==UserScript==
// @name HangDisabledStart
// @author Alice
// @version 1.0.0
// ==/UserScript==
while (true) {}
`)

	doneCh := make(chan JsReloadResult, 1)
	go func() {
		res, _ := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true})
		doneCh <- res
	}()

	snap := waitForReloadStatus(t, d, "loading hang.js", func(s JsReloadSnapshot) bool {
		return s.State == JsReloadStateLoading && s.CurrentScript != nil
	})
	if _, _, err := d.JsInterruptReload(JsInterruptRequest{
		OpID:        snap.OpID,
		ExecID:      snap.CurrentScript.ExecID,
		LoopVersion: snap.LoopVersion,
	}); err != nil {
		t.Fatalf("interrupt failed: %v", err)
	}
	res := <-doneCh
	if !res.Interrupted {
		t.Fatalf("expected interrupted result, got %+v", res)
	}
	if d.Config.JsEnable {
		t.Fatal("expected JsEnable restored to false when reload was interrupted")
	}
}

func TestJsScriptListSnapshotClonesSlices(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)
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
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)
	scriptPath := writeTestJSScript(t, d, "race_target.js", `// ==UserScript==
// @name RaceTarget
// @author Alice
// @version 1.0.0
// ==/UserScript==
`)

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
			_ = d.discoverJsScripts()
		}
	}()
	go func() {
		defer wg.Done()
		for range 25 {
			_, _ = d.JsScriptListSnapshot()
			_ = d.JsFindScriptByFilename(scriptPath)
		}
	}()
	// 同步并发执行 d.Save(false)，验证 DisabledJsScripts 与 JsEnable 快照不会触发 map 并发读写崩溃。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 25 {
			d.MarkModified()
			d.Save(false)
		}
	}()
	wg.Wait()
}

func TestJsReloadInterruptUnsticksEventLoopBetweenScripts(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	// 01 脚本立即返回，但通过 setTimeout(..., 0) 在下一脚本进入 RunOnLoop 前将事件循环卡死。
	writeTestJSScript(t, d, "01_timer_hang.js", `// ==UserScript==
// @name TimerHang
// @author Alice
// @version 1.0.0
// ==/UserScript==
setTimeout(function() { while (true) {} }, 0);
`)
	writeTestJSScript(t, d, "02_after_timer.js", `// ==UserScript==
// @name AfterTimer
// @author Bob
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('after-timer-ext', 'Bob', '1.0.0');
seal.ext.register(ext);
`)

	doneCh := make(chan JsReloadResult, 1)
	go func() {
		res, _ := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true})
		doneCh <- res
	}()

	// 等待进入 Loading 且循环已开始（可能处于 activeExec==nil 的脚本间隙）。
	snap := waitForReloadStatus(t, d, "loading with hung timer", func(s JsReloadSnapshot) bool {
		return s.State == JsReloadStateLoading && s.OpID != "" && s.LoopVersion > 0 && s.CurrentScript == nil
	})

	if _, _, err := d.JsInterruptReload(JsInterruptRequest{
		OpID:        snap.OpID,
		LoopVersion: snap.LoopVersion,
	}); err != nil {
		t.Fatalf("expected gap interrupt to succeed, got err=%v", err)
	}

	select {
	case res := <-doneCh:
		if !res.Interrupted || res.State != JsReloadStateInterrupted {
			t.Fatalf("expected reload interrupted after gap timer hang, got %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reload remained wedged after gap interrupt")
	}
}

func TestJsLoopManagerSetLoopInterruptsHungOldLoopWithoutHoldingLock(t *testing.T) {
	mgr := NewJsLoopManager()
	loop := eventloop.NewEventLoop(eventloop.EnableConsole(false))
	var interruptFn func(any)
	loop.Run(func(vm *goja.Runtime) {
		interruptFn = func(v any) { vm.Interrupt(v) }
	})
	ver := mgr.SetLoopWithInterrupt(loop, interruptFn)
	if ver != 1 {
		t.Fatalf("expected version=1, got %d", ver)
	}
	go loop.StartInForeground()

	entered := make(chan struct{})
	loop.RunOnLoop(func(vm *goja.Runtime) {
		close(entered)
		_, _ = vm.RunString("while (true) {}")
	})
	<-entered

	done := make(chan int64, 1)
	go func() {
		done <- mgr.SetLoop(nil)
	}()

	select {
	case nextVer := <-done:
		if nextVer != 2 {
			t.Fatalf("expected version=2, got %d", nextVer)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SetLoop(nil) deadlocked terminating hung old EventLoop")
	}
}

func TestJsRecoverKeepStoppedRejectsNonInterruptedAndBlankSkipTargets(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)

	writeTestJSScript(t, d, "ok.js", `// ==UserScript==
// @name OkRecover
// @author Alice
// @version 1.0.0
// ==/UserScript==
let ext = seal.ext.new('ok-recover-ext', 'Alice', '1.0.0');
seal.ext.register(ext);
`)
	if _, err := d.JsReloadWithOptions(JsReloadOptions{Trigger: "web", NonBlocking: true}); err != nil {
		t.Fatalf("initial reload failed: %v", err)
	}

	// 当前状态为 Completed，keep_stopped 必须返回 ErrJsReloadNotInterrupted 而非伪成功。
	if _, _, err := d.JsRecoverReload(JsReloadRecoverModeKeepStopped, nil); !errors.Is(err, ErrJsReloadNotInterrupted) {
		t.Fatalf("expected ErrJsReloadNotInterrupted when completed, got %v", err)
	}

	// 全空白 skipScripts 不应绕过缺目标校验。
	if _, _, err := d.JsRecoverReload(JsReloadRecoverModeSkipScript, []string{"   ", "\t"}); !errors.Is(err, ErrJsReloadMissingSkipTarget) {
		t.Fatalf("expected ErrJsReloadMissingSkipTarget for blank skipScripts, got %v", err)
	}

	// 验证跨平台反斜杠路径规范化。
	if got := normalizeJsScriptTarget("./data\\default\\scripts\\hang.js"); got != "data/default/scripts/hang.js" {
		t.Fatalf("unexpected normalized path: %q", got)
	}
}

func TestJsScriptTaskDispatchesOnLoopAndSkipsDuringReload(t *testing.T) {
	t.Chdir(t.TempDir())
	d := newJSReloadTestDice(t)
	d.JsInit()

	ran := make(chan struct{}, 1)
	task := JsScriptTask{
		dice:        d,
		key:         "k1",
		lock:        &sync.Mutex{},
		logger:      d.Logger,
		loopMgr:     d.ExtLoopManager,
		loopVersion: d.ExtLoopManager.CurrentVersion(),
		task: func(_ JsScriptTaskCtx) {
			ran <- struct{}{}
		},
	}

	// 重载期间定时任务必须跳过，不得并发进入 VM。
	d.jsReloading.Store(true)
	task.run()
	select {
	case <-ran:
		t.Fatal("expected JsScriptTask.run skipped while JsReloading is true")
	default:
	}

	// 非重载态应成功派发至 EventLoop 执行。
	d.jsReloading.Store(false)
	task.run()
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("expected JsScriptTask.run to execute on EventLoop when idle")
	}
}
