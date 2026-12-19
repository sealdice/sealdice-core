package dice

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"go.uber.org/zap"
)

// 回归测试 #1926：cron 触发的插件定时任务必须在事件循环上执行，
// 不能与 setTimeout/setInterval 回调并发访问同一个 goja.Runtime。
// 配合 -race 运行时，若任务直接在 cron 协程里调用 JS 函数会被检测为数据竞争。
func TestJsScriptTaskRunsOnEventLoop(t *testing.T) {
	loop := eventloop.NewEventLoop()
	loop.Start()

	mgr := NewJsLoopManager()
	version := mgr.SetLoop(loop)
	defer mgr.SetLoop(nil) // Terminate，避免泄漏协程

	var fn func(JsScriptTaskCtx)
	ready := make(chan error, 1)
	loop.RunOnLoop(func(vm *goja.Runtime) {
		v, err := vm.RunString(`
			globalThis.state = { busy: false, overlap: 0, taskRuns: 0, arr: [] };
			function work() {
				for (let i = 0; i < 200; i++) { state.arr.push({ i }); }
				state.arr.length = 0;
			}
			setInterval(() => { state.busy = true; work(); state.busy = false; }, 0);
			(ctx) => { if (state.busy) state.overlap++; work(); state.taskRuns++; };
		`)
		if err == nil {
			err = vm.ExportTo(v, &fn)
		}
		ready <- err
	})
	if err := <-ready; err != nil {
		t.Fatalf("初始化脚本失败: %v", err)
	}

	task := &JsScriptTask{
		key:         "test",
		task:        fn,
		lock:        &sync.Mutex{},
		logger:      zap.NewNop().Sugar(),
		loopManager: mgr,
		loopVersion: version,
	}

	const workers, perWorker = 8, 25
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				task.run()
			}
		}()
	}
	wg.Wait()

	type result struct{ runs, overlap int64 }
	resCh := make(chan result, 1)
	loop.RunOnLoop(func(vm *goja.Runtime) {
		st := vm.Get("state").ToObject(vm)
		resCh <- result{st.Get("taskRuns").ToInteger(), st.Get("overlap").ToInteger()}
	})
	res := <-resCh
	if res.runs != workers*perWorker {
		t.Fatalf("任务执行次数 = %d，期望 %d", res.runs, workers*perWorker)
	}
	if res.overlap != 0 {
		t.Fatalf("任务与 setInterval 回调发生了 %d 次并发执行", res.overlap)
	}
}

// JS 环境重载后（loop 版本变化），旧任务应跳过执行且不会卡住，
// 也不能跑到替换后的新 loop 上。
func TestJsScriptTaskSkipsStaleLoop(t *testing.T) {
	oldLoop := eventloop.NewEventLoop()
	oldLoop.Start()
	mgr := NewJsLoopManager()
	version := mgr.SetLoop(oldLoop)

	// 模拟重载：装上一个正在运行的新 loop，旧 loop 被终止，版本号递增
	newLoop := eventloop.NewEventLoop()
	newLoop.Start()
	mgr.SetLoop(newLoop)
	defer mgr.SetLoop(nil)

	var called atomic.Bool
	task := &JsScriptTask{
		task:        func(JsScriptTaskCtx) { called.Store(true) },
		lock:        &sync.Mutex{},
		logger:      zap.NewNop().Sugar(),
		loopManager: mgr,
		loopVersion: version,
	}

	done := make(chan struct{})
	go func() {
		task.run()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("过期任务的 run() 没有返回")
	}
	// 确认新 loop 上已排队的工作都处理完后，任务仍未被执行
	flushed := make(chan struct{})
	newLoop.RunOnLoop(func(*goja.Runtime) { close(flushed) })
	<-flushed
	if called.Load() {
		t.Fatal("过期任务不应被执行，也不应跑到新 loop 上")
	}
}
