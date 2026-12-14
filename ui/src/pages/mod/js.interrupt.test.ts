// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { defineComponent, h, nextTick } from 'vue';
import { createPinia, disposePinia, type Pinia } from 'pinia';
import { mount, type VueWrapper } from '@vue/test-utils';
import { QueryClient, VueQueryPlugin } from '@tanstack/vue-query';
import type { InternalAxiosRequestConfig } from 'axios';
import { client } from '@/api';
import { useAuthStore } from '@/features/auth/store';
import JsPage from './js.vue';

const dialogDestroySpy = vi.fn();
const dialogWarningSpy = vi.fn((_opts?: unknown) => ({ destroy: dialogDestroySpy }));
const messageSpy = {
  info: vi.fn(),
  success: vi.fn(),
  warning: vi.fn(),
  error: vi.fn(),
};

vi.mock('pro-naive-ui', () => ({ createProSearchForm: vi.fn() }));
vi.mock('@/components/js/JsListView.vue', () => ({
  default: defineComponent({ template: '<div data-testid="js-list-stub" />' }),
}));
vi.mock('@/components/js/JsConfigView.vue', () => ({
  default: defineComponent({ template: '<div data-testid="js-config-stub" />' }),
}));
vi.mock('@/components/js/JsDataView.vue', () => ({
  default: defineComponent({ template: '<div data-testid="js-data-stub" />' }),
}));

vi.mock('naive-ui', async original => ({
  ...(await original<typeof import('naive-ui')>()),
  useMessage: () => messageSpy,
  useDialog: () => ({ warning: dialogWarningSpy }),
}));

const originalAdapter = client.instance.defaults.adapter;
let wrapper: VueWrapper | undefined;
let queryClient: QueryClient;
let pinia: Pinia;

afterEach(() => {
  wrapper?.unmount();
  queryClient?.clear();
  if (pinia) {
    useAuthStore(pinia).clearAccessToken();
    disposePinia(pinia);
  }
  client.instance.defaults.adapter = originalAdapter;
  dialogDestroySpy.mockReset();
  dialogWarningSpy.mockClear();
  messageSpy.info.mockReset();
  messageSpy.success.mockReset();
  messageSpy.warning.mockReset();
  messageSpy.error.mockReset();
});

function response(config: InternalAxiosRequestConfig, item: unknown) {
  return { data: { item }, config, status: 200, statusText: 'OK', headers: {} };
}

async function flushUi() {
  await new Promise(resolve => setTimeout(resolve, 20));
  await nextTick();
}

function mountJsPage() {
  pinia = createPinia();
  useAuthStore(pinia).setAccessToken('js-interrupt-test');
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  wrapper = mount(JsPage, {
    global: {
      plugins: [pinia, [VueQueryPlugin, { queryClient }]],
      stubs: {
        PageHeader: { template: '<div><slot /></div>' },
        FeatureDisabledState: { template: '<div />' },
      },
    },
  });
  return wrapper;
}

type CapturedDialogOpts = {
  title: string;
  content: () => ReturnType<typeof h>;
  action: () => ReturnType<typeof h>;
};

describe('JS 页面中断确认与跳过确认三按钮流程', () => {
  it('点击「中断本次重载」弹出三按钮确认框，点「禁用问题脚本」中断禁用后自动继续加载其余脚本', async () => {
    const calls: Array<{ path: string; body: unknown }> = [];
    let currentState: 'loading' | 'interrupted' | 'completed' = 'loading';
    let currentOpId = 'js-reload-1';

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      const body = config.data ? JSON.parse(config.data) : undefined;
      if (path.endsWith('/js/status')) return response(config, { status: true });
      if (path.endsWith('/js/record')) return response(config, { outputs: [] });
      if (path.endsWith('/js/reload/interrupt')) {
        calls.push({ path, body });
        currentState = 'interrupted';
        return response(config, {
          accepted: true,
          message: '已请求中断，正在等待当前操作返回',
          status: {
            state: 'interrupted',
            opId: currentOpId,
            trigger: 'web',
            loopVersion: 1,
            startedAt: 1000,
            finishedAt: 3300,
            elapsedMs: 2300,
            totalScripts: 3,
            loadedScripts: 1,
            currentIndex: 2,
            interruptedScript: {
              execId: 'js-reload-1-exec-2',
              name: 'HangPlugin',
              author: 'Tester',
              filename: './data/default/scripts/hang.js',
              displayFile: 'hang.js',
              startedAt: 1000,
              elapsedMs: 2300,
            },
            interruptRequested: true,
            interruptRequestedAt: 3200,
            runtimeActive: false,
            keepStopped: false,
            skippedScripts: [],
            message: '本次重载已被骰主手动中断',
          },
        });
      }
      if (path.endsWith('/js/disable')) {
        calls.push({ path, body });
        return response(config, { success: true });
      }
      if (path.endsWith('/js/reload/recover')) {
        calls.push({ path, body });
        currentState = 'completed';
        currentOpId = 'js-reload-2';
        return response(config, {
          success: true,
          opId: currentOpId,
          state: 'completed',
          interrupted: false,
          skippedScripts: [],
          message: '重载完成',
        });
      }
      if (path.endsWith('/js/reload/status')) {
        return response(config, {
          state: currentState,
          opId: currentOpId,
          trigger: 'web',
          loopVersion: currentState === 'completed' ? 2 : 1,
          startedAt: 1000,
          finishedAt: currentState === 'loading' ? 0 : 3500,
          elapsedMs: 3200,
          totalScripts: currentState === 'completed' ? 2 : 3,
          loadedScripts: currentState === 'completed' ? 2 : 1,
          currentIndex: 2,
          currentScript:
            currentState === 'loading'
              ? {
                  execId: 'js-reload-1-exec-2',
                  name: 'HangPlugin',
                  author: 'Tester',
                  filename: './data/default/scripts/hang.js',
                  displayFile: 'hang.js',
                  startedAt: 1000,
                  elapsedMs: 3200,
                }
              : undefined,
          interruptedScript:
            currentState === 'interrupted'
              ? {
                  execId: 'js-reload-1-exec-2',
                  name: 'HangPlugin',
                  author: 'Tester',
                  filename: './data/default/scripts/hang.js',
                  displayFile: 'hang.js',
                  startedAt: 1000,
                  elapsedMs: 2300,
                }
              : undefined,
          interruptRequested: currentState === 'interrupted',
          interruptRequestedAt: currentState === 'interrupted' ? 3200 : 0,
          runtimeActive: currentState === 'completed',
          keepStopped: false,
          skippedScripts: [],
          message: currentState === 'completed' ? '重载完成' : '正在加载脚本 hang.js',
        });
      }
      return response(config, {});
    };

    const page = mountJsPage();
    await flushUi();

    const interruptBtn = page
      .findAll('button')
      .find(btn => btn.text().includes('中断本次重载'));
    expect(interruptBtn).toBeDefined();
    await interruptBtn!.trigger('click');

    expect(dialogWarningSpy).toHaveBeenCalledTimes(1);
    const dialogOpts = dialogWarningSpy.mock.calls[0]![0] as CapturedDialogOpts;
    expect(dialogOpts.title).toBe('确认中断本次重载');

    const contentWrapper = mount(defineComponent({ render: () => dialogOpts.content() }));
    expect(contentWrapper.text()).toContain('如果你认为这是一次卡死，请直接选择“禁用问题脚本”');
    expect(contentWrapper.text()).toContain('自动继续加载其余脚本');
    expect(contentWrapper.text()).toContain('下次正常重启仍会加载它');
    contentWrapper.unmount();

    const actionWrapper = mount(defineComponent({ render: () => dialogOpts.action() }));
    const buttonTexts = actionWrapper.findAll('button').map(b => b.text().trim());
    expect(buttonTexts).toEqual(['继续等待', '仅中断', '禁用问题脚本']);

    // 点击「继续等待」仅关闭弹窗，不调用接口
    await actionWrapper.findAll('button')[0]!.trigger('click');
    expect(dialogDestroySpy).toHaveBeenCalledTimes(1);
    expect(calls).toHaveLength(0);

    // 点击「仅中断」仅发送中断信号，不禁用也不自动继续加载
    await actionWrapper.findAll('button')[1]!.trigger('click');
    await flushUi();
    expect(calls.map(c => c.path)).toEqual(['/sd-api/v2/js/reload/interrupt']);

    // 重置回 loading 态后，点击「禁用问题脚本」依次发送中断、持久化禁用，并自动调用 reload_all 继续加载其余脚本
    currentState = 'loading';
    calls.length = 0;
    await page.vm.$nextTick();
    await actionWrapper.findAll('button')[2]!.trigger('click');
    await flushUi();
    expect(calls).toEqual([
      {
        path: '/sd-api/v2/js/reload/interrupt',
        body: { opId: 'js-reload-1', loopVersion: 1 },
      },
      {
        path: '/sd-api/v2/js/disable',
        body: { name: 'HangPlugin' },
      },
      {
        path: '/sd-api/v2/js/reload/recover',
        body: { mode: 'reload_all' },
      },
    ]);
    expect(messageSpy.success).toHaveBeenCalledWith(
      '已永久禁用「HangPlugin」并继续加载其余 JS 扩展'
    );
    actionWrapper.unmount();
  });

  it('点击「跳过该脚本重新加载」弹出三按钮确认框，支持「取消」「仅本次跳过」「禁用问题脚本」', async () => {
    const calls: Array<{ path: string; body: unknown }> = [];

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      const body = config.data ? JSON.parse(config.data) : undefined;
      if (path.endsWith('/js/status')) return response(config, { status: true });
      if (path.endsWith('/js/record')) return response(config, { outputs: [] });
      if (path.endsWith('/js/disable')) {
        calls.push({ path, body });
        return response(config, { success: true });
      }
      if (path.endsWith('/js/reload/recover')) {
        calls.push({ path, body });
        return response(config, {
          success: true,
          opId: 'js-reload-2',
          state: 'completed',
          interrupted: false,
          skippedScripts: [],
          message: '重载完成',
        });
      }
      if (path.endsWith('/js/reload/status')) {
        return response(config, {
          state: 'interrupted',
          opId: 'js-reload-1',
          trigger: 'web',
          loopVersion: 1,
          startedAt: 1000,
          finishedAt: 5000,
          elapsedMs: 4000,
          totalScripts: 2,
          loadedScripts: 1,
          currentIndex: 2,
          interruptedScript: {
            execId: 'js-reload-1-exec-2',
            name: 'HangPlugin',
            author: 'Tester',
            filename: './data/default/scripts/hang.js',
            displayFile: 'hang.js',
            startedAt: 1000,
            elapsedMs: 4000,
          },
          interruptRequested: true,
          interruptRequestedAt: 4900,
          runtimeActive: false,
          keepStopped: false,
          skippedScripts: [],
          message: '本次重载已被骰主手动中断',
        });
      }
      return response(config, {});
    };

    const page = mountJsPage();
    await flushUi();

    const skipBtn = page
      .findAll('button')
      .find(btn => btn.text().includes('跳过该脚本重新加载'));
    expect(skipBtn).toBeDefined();
    await skipBtn!.trigger('click');

    expect(dialogWarningSpy).toHaveBeenCalledTimes(1);
    const dialogOpts = dialogWarningSpy.mock.calls[0]![0] as CapturedDialogOpts;
    expect(dialogOpts.title).toBe('确认跳过该脚本并继续加载');

    const contentWrapper = mount(defineComponent({ render: () => dialogOpts.content() }));
    expect(contentWrapper.text()).toContain('如果你认为这是一次卡死，请直接禁用问题脚本');
    expect(contentWrapper.text()).toContain('下次正常重启时仍会加载它');
    contentWrapper.unmount();

    const actionWrapper = mount(defineComponent({ render: () => dialogOpts.action() }));
    const buttonTexts = actionWrapper.findAll('button').map(b => b.text().trim());
    expect(buttonTexts).toEqual(['取消', '仅本次跳过', '禁用问题脚本']);

    // 点击「仅本次跳过」仅触发 skip_script 恢复，不禁用脚本
    await actionWrapper.findAll('button')[1]!.trigger('click');
    await flushUi();
    expect(calls).toEqual([
      {
        path: '/sd-api/v2/js/reload/recover',
        body: { mode: 'skip_script', skipScripts: ['./data/default/scripts/hang.js'] },
      },
    ]);

    // 点击「禁用问题脚本」按序持久化禁用并重新加载全部
    calls.length = 0;
    await actionWrapper.findAll('button')[2]!.trigger('click');
    await flushUi();
    expect(calls).toEqual([
      { path: '/sd-api/v2/js/disable', body: { name: 'HangPlugin' } },
      { path: '/sd-api/v2/js/reload/recover', body: { mode: 'reload_all' } },
    ]);
    actionWrapper.unmount();
  });

  it('临时跳过警告栏点击行内「永久禁用」时调用禁用接口并切换为已永久禁用状态', async () => {
    const disabledPayloads: unknown[] = [];

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      if (path.endsWith('/js/status')) return response(config, { status: true });
      if (path.endsWith('/js/record')) return response(config, { outputs: [] });
      if (path.endsWith('/js/disable')) {
        disabledPayloads.push(JSON.parse(config.data));
        return response(config, { success: true });
      }
      if (path.endsWith('/js/reload/status')) {
        return response(config, {
          state: 'completed',
          opId: 'js-reload-3',
          trigger: 'web',
          loopVersion: 3,
          startedAt: 1000,
          finishedAt: 1500,
          elapsedMs: 500,
          totalScripts: 1,
          loadedScripts: 1,
          currentIndex: 1,
          interruptRequested: false,
          interruptRequestedAt: 0,
          runtimeActive: true,
          keepStopped: false,
          skippedScripts: [
            {
              name: 'HangPlugin',
              author: 'Tester',
              filename: './data/default/scripts/hang.js',
              reason: '本次恢复由骰主选择跳过',
            },
          ],
          message: '重载完成',
        });
      }
      return response(config, {});
    };

    const page = mountJsPage();
    await flushUi();

    const disableInlineBtn = page
      .findAll('button')
      .find(btn => btn.text().trim() === '永久禁用');
    expect(disableInlineBtn).toBeDefined();
    await disableInlineBtn!.trigger('click');
    await flushUi();

    expect(disabledPayloads).toEqual([{ name: 'HangPlugin' }]);
    expect(page.text()).toContain('已永久禁用');
    expect(messageSpy.success).toHaveBeenCalledWith('已永久禁用「HangPlugin」，下次重启将不再加载');
  });
});
