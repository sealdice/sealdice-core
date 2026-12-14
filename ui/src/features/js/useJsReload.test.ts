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
});
