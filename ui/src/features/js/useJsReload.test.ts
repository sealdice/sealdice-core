// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { defineComponent, h, ref } from 'vue';
import { mount, type VueWrapper } from '@vue/test-utils';
import type { InternalAxiosRequestConfig } from 'axios';
import { client } from '@/api';
import { useJsReload } from './useJsReload';

const originalAdapter = client.instance.defaults.adapter;
let wrapper: VueWrapper | undefined;

afterEach(() => {
  wrapper?.unmount();
  wrapper = undefined;
  client.instance.defaults.adapter = originalAdapter;
  vi.useRealTimers();
});

function okResponse(config: InternalAxiosRequestConfig, item: unknown) {
  return { config, data: { item }, status: 200, statusText: 'OK', headers: {} };
}

function mountUseJsReload(onSettled?: () => void) {
  const enabled = ref(true);
  let api!: ReturnType<typeof useJsReload>;
  const Host = defineComponent({
    setup() {
      api = useJsReload({ enabled, onSettled });
      return () => h('div');
    },
  });
  wrapper = mount(Host);
  return { api, enabled };
}

describe('useJsReload', () => {
  it('发起重载后立即轮询状态，并携带绑定三元组触发中断与跳过脚本恢复', async () => {
    let finishReload!: (interrupted: boolean) => void;
    let interruptPayload: Record<string, unknown> | undefined;
    let recoverPayload: Record<string, unknown> | undefined;
    let currentState: Record<string, unknown> = {
      state: 'idle',
      opId: '',
      trigger: '',
      loopVersion: 0,
      startedAt: 0,
      finishedAt: 0,
      elapsedMs: 0,
      totalScripts: 0,
      loadedScripts: 0,
      currentIndex: 0,
      interruptRequested: false,
      interruptRequestedAt: 0,
      runtimeActive: true,
      keepStopped: false,
      skippedScripts: [],
      message: '',
    };

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      if (path.endsWith('/js/reload/status')) {
        return okResponse(config, structuredClone(currentState));
      }
      if (path.endsWith('/js/reload') && config.method === 'post') {
        currentState = {
          ...currentState,
          state: 'loading',
          opId: 'js-reload-7',
          trigger: 'web',
          loopVersion: 3,
          elapsedMs: 1200,
          totalScripts: 36,
          loadedScripts: 11,
          currentIndex: 12,
          currentScript: {
            execId: 'js-reload-7-exec-12',
            name: 'Example Plugin',
            author: 'ExampleAuthor',
            filename: './data/default/scripts/example.js',
            displayFile: 'example.js',
            startedAt: Date.now() - 1200,
            elapsedMs: 1200,
          },
          runtimeActive: false,
        };
        const interrupted = await new Promise<boolean>(resolve => {
          finishReload = resolve;
        });
        return okResponse(config, {
          success: !interrupted,
          interrupted,
          state: interrupted ? 'interrupted' : 'completed',
          opId: 'js-reload-7',
          message: interrupted ? '本次重载已中断' : 'JS 扩展已重载',
          interruptedScript: currentState.interruptedScript,
        });
      }
      if (path.endsWith('/js/reload/interrupt') && config.method === 'post') {
        interruptPayload = JSON.parse(String(config.data));
        currentState = {
          ...currentState,
          state: 'interrupting',
          interruptRequested: true,
          message: '已请求中断，正在等待当前操作返回',
        };
        return okResponse(config, {
          accepted: true,
          alreadyRequested: false,
          message: '已请求中断，正在等待当前操作返回',
          status: structuredClone(currentState),
        });
      }
      if (path.endsWith('/js/reload/recover') && config.method === 'post') {
        recoverPayload = JSON.parse(String(config.data));
        currentState = {
          ...currentState,
          state: 'completed',
          interruptRequested: false,
          currentScript: undefined,
          interruptedScript: undefined,
          runtimeActive: true,
          skippedScripts: [
            {
              name: 'Example Plugin',
              author: 'ExampleAuthor',
              filename: './data/default/scripts/example.js',
              reason: '本次恢复由骰主选择跳过',
            },
          ],
          message: '重载完成，本次跳过 1 个脚本',
        };
        return okResponse(config, {
          success: true,
          interrupted: false,
          state: 'completed',
          opId: 'js-reload-8',
          skippedScripts: currentState.skippedScripts,
          message: '重载完成，本次跳过 1 个脚本',
        });
      }
      return okResponse(config, {});
    };

    const settled = vi.fn();
    const { api } = mountUseJsReload(settled);
    await vi.waitFor(() => expect(api.status.value.state).toBe('idle'));

    const reloadPromise = api.reload();
    await vi.waitFor(() => expect(api.status.value.state).toBe('loading'));
    expect(api.status.value.currentScript?.displayFile).toBe('example.js');

    const intrResp = await api.interrupt();
    expect(intrResp.accepted).toBe(true);
    expect(interruptPayload).toEqual({
      opId: 'js-reload-7',
      execId: 'js-reload-7-exec-12',
      loopVersion: 3,
    });
    expect(api.status.value.state).toBe('interrupting');

    currentState = {
      ...currentState,
      state: 'interrupted',
      currentScript: undefined,
      interruptedScript: {
        execId: 'js-reload-7-exec-12',
        name: 'Example Plugin',
        author: 'ExampleAuthor',
        filename: './data/default/scripts/example.js',
        displayFile: 'example.js',
        startedAt: Date.now() - 2000,
        elapsedMs: 2000,
      },
      message: '本次重载已在脚本 example.js 处中断，JS 扩展暂时停止',
    };
    finishReload(true);

    const reloadResult = await reloadPromise;
    expect(reloadResult.interrupted).toBe(true);
    expect(reloadResult.success).toBe(false);
    expect(api.status.value.state).toBe('interrupted');
    expect(settled).toHaveBeenCalledTimes(1);

    const recoverRes = await api.recover('skip_script', ['./data/default/scripts/example.js']);
    expect(recoverPayload).toEqual({
      mode: 'skip_script',
      skipScripts: ['./data/default/scripts/example.js'],
    });
    expect(recoverRes.success).toBe(true);
    expect(api.status.value.state).toBe('completed');
    expect(api.status.value.skippedScripts).toHaveLength(1);
  });

  it('页面刷新重新挂载时自动恢复正在进行的重载状态', async () => {
    client.instance.defaults.adapter = async config =>
      okResponse(config, {
        state: 'loading',
        opId: 'js-reload-99',
        trigger: 'web',
        loopVersion: 5,
        startedAt: Date.now() - 5000,
        finishedAt: 0,
        elapsedMs: 5000,
        totalScripts: 10,
        loadedScripts: 3,
        currentIndex: 4,
        currentScript: {
          execId: 'js-reload-99-exec-4',
          name: 'SlowPlugin',
          author: 'AuthorA',
          filename: './data/default/scripts/slow.js',
          displayFile: 'slow.js',
          startedAt: Date.now() - 5000,
          elapsedMs: 5000,
        },
        interruptRequested: false,
        interruptRequestedAt: 0,
        runtimeActive: false,
        keepStopped: false,
        skippedScripts: [],
        message: '正在加载脚本 slow.js',
      });

    const { api } = mountUseJsReload();
    await vi.waitFor(() => expect(api.status.value.state).toBe('loading'));
    expect(api.status.value.opId).toBe('js-reload-99');
    expect(api.isBusy.value).toBe(true);
  });

  it('reload 请求与状态轮询同时发生网络错误时停止轮询，不陷入无限重试', async () => {
    vi.useFakeTimers();
    let statusCalls = 0;

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      if (path.endsWith('/js/reload/status')) {
        statusCalls++;
        if (statusCalls === 1) {
          return okResponse(config, {
            state: 'idle',
            opId: '',
            trigger: '',
            loopVersion: 0,
            startedAt: 0,
            finishedAt: 0,
            elapsedMs: 0,
            totalScripts: 0,
            loadedScripts: 0,
            currentIndex: 0,
            interruptRequested: false,
            interruptRequestedAt: 0,
            runtimeActive: true,
            keepStopped: false,
            skippedScripts: [],
            message: '',
          });
        }
        throw new Error('network error');
      }
      if (path.endsWith('/js/reload') && config.method === 'post') {
        throw new Error('reload failed');
      }
      return okResponse(config, {});
    };

    const { api } = mountUseJsReload();
    await Promise.resolve();
    await Promise.resolve();
    expect(api.status.value.state).toBe('idle');

    await expect(api.reload()).rejects.toThrow('reload failed');
    expect(api.reloadingAction.value).toBe(false);

    const callsAfterSettled = statusCalls;
    await vi.advanceTimersByTimeAsync(2000);
    expect(statusCalls).toBe(callsAfterSettled);
  });

  it('组件卸载时若在途状态请求稍后返回 loading，不复活轮询与计时器', async () => {
    vi.useFakeTimers();
    let statusCalls = 0;
    let resolveInitialStatus!: () => void;

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      if (path.endsWith('/js/reload/status')) {
        statusCalls++;
        await new Promise<void>(resolve => {
          resolveInitialStatus = resolve;
        });
        return okResponse(config, {
          state: 'loading',
          opId: 'js-reload-unmount',
          trigger: 'web',
          loopVersion: 1,
          startedAt: Date.now() - 1000,
          finishedAt: 0,
          elapsedMs: 1000,
          totalScripts: 2,
          loadedScripts: 0,
          currentIndex: 1,
          interruptRequested: false,
          interruptRequestedAt: 0,
          runtimeActive: false,
          keepStopped: false,
          skippedScripts: [],
          message: 'loading',
        });
      }
      return okResponse(config, {});
    };

    const { api } = mountUseJsReload();
    await Promise.resolve();
    await Promise.resolve();
    expect(statusCalls).toBe(1);

    wrapper!.unmount();
    wrapper = undefined;

    resolveInitialStatus();
    await Promise.resolve();
    await Promise.resolve();
    await vi.advanceTimersByTimeAsync(2000);

    expect(statusCalls).toBe(1);
    expect(api.elapsedMs.value).toBe(0);
  });

  it('interrupt 传入冻结三元组时不受后续状态漂移影响，且 fetchStatus(true) 会排队覆盖旧轮询', async () => {
    let interruptPayload: Record<string, unknown> | undefined;
    let resolveFirstPoll!: () => void;
    let statusCallCount = 0;

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      if (path.endsWith('/js/reload/status')) {
        statusCallCount++;
        if (statusCallCount === 1) {
          return okResponse(config, {
            state: 'loading',
            opId: 'js-reload-20',
            trigger: 'web',
            loopVersion: 4,
            startedAt: Date.now() - 500,
            finishedAt: 0,
            elapsedMs: 500,
            totalScripts: 2,
            loadedScripts: 0,
            currentIndex: 1,
            currentScript: {
              execId: 'js-reload-20-exec-1',
              name: 'ScriptA',
              author: 'Tester',
              filename: './data/default/scripts/a.js',
              displayFile: 'a.js',
              startedAt: Date.now() - 500,
              elapsedMs: 500,
            },
            interruptRequested: false,
            interruptRequestedAt: 0,
            runtimeActive: false,
            keepStopped: false,
            skippedScripts: [],
            message: 'loading a.js',
          });
        }
        if (statusCallCount === 2) {
          await new Promise<void>(resolve => {
            resolveFirstPoll = resolve;
          });
          return okResponse(config, {
            state: 'loading',
            opId: 'js-reload-20',
            trigger: 'web',
            loopVersion: 4,
            startedAt: Date.now() - 1000,
            finishedAt: 0,
            elapsedMs: 1000,
            totalScripts: 2,
            loadedScripts: 1,
            currentIndex: 2,
            currentScript: {
              execId: 'js-reload-20-exec-2',
              name: 'ScriptB',
              author: 'Tester',
              filename: './data/default/scripts/b.js',
              displayFile: 'b.js',
              startedAt: Date.now() - 100,
              elapsedMs: 100,
            },
            interruptRequested: false,
            interruptRequestedAt: 0,
            runtimeActive: false,
            keepStopped: false,
            skippedScripts: [],
            message: 'loading b.js',
          });
        }
        return okResponse(config, {
          state: 'interrupted',
          opId: 'js-reload-20',
          trigger: 'web',
          loopVersion: 4,
          startedAt: Date.now() - 1500,
          finishedAt: Date.now(),
          elapsedMs: 1500,
          totalScripts: 2,
          loadedScripts: 1,
          currentIndex: 2,
          interruptRequested: true,
          interruptRequestedAt: Date.now() - 100,
          runtimeActive: false,
          keepStopped: false,
          skippedScripts: [],
          message: 'interrupted',
        });
      }
      if (path.endsWith('/js/reload/interrupt') && config.method === 'post') {
        interruptPayload = JSON.parse(String(config.data));
        return okResponse(config, {
          accepted: true,
          alreadyRequested: false,
          message: 'accepted',
          status: {
            state: 'interrupting',
            opId: 'js-reload-20',
            trigger: 'web',
            loopVersion: 4,
            startedAt: Date.now() - 1200,
            finishedAt: 0,
            elapsedMs: 1200,
            totalScripts: 2,
            loadedScripts: 1,
            currentIndex: 2,
            interruptRequested: true,
            interruptRequestedAt: Date.now(),
            runtimeActive: false,
            keepStopped: false,
            skippedScripts: [],
            message: 'interrupting',
          },
        });
      }
      return okResponse(config, {});
    };

    const { api } = mountUseJsReload();
    await vi.waitFor(() => expect(api.status.value.currentScript?.execId).toBe('js-reload-20-exec-1'));

    const frozenTarget = {
      opId: api.status.value.opId,
      execId: api.status.value.currentScript?.execId,
      loopVersion: api.status.value.loopVersion,
    };

    // 发起普通轮询（在途返回 ScriptB）并同时排队一次强制刷新（返回 interrupted）
    const slowPoll = api.fetchStatus();
    const forcedRefresh = api.fetchStatus(true);
    await vi.waitFor(() => expect(typeof resolveFirstPoll).toBe('function'));
    resolveFirstPoll();
    await slowPoll;
    const latest = await forcedRefresh;
    expect(latest.state).toBe('interrupted');
    expect(api.status.value.state).toBe('interrupted');

    // 使用冻结三元组调用 interrupt，应仍携带 exec-1 而非漂移后的状态
    await api.interrupt(frozenTarget);
    expect(interruptPayload).toEqual({
      opId: 'js-reload-20',
      execId: 'js-reload-20-exec-1',
      loopVersion: 4,
    });
  });
});
