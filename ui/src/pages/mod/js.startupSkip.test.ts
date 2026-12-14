// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mount, type VueWrapper } from '@vue/test-utils';
import { createPinia, disposePinia, type Pinia } from 'pinia';
import { QueryClient, VueQueryPlugin } from '@tanstack/vue-query';
import type { InternalAxiosRequestConfig } from 'axios';
import { client } from '@/api';
import { useAuthStore } from '@/features/auth/store';
import JsPage from './js.vue';

vi.mock('naive-ui', async original => ({
  ...(await original<typeof import('naive-ui')>()),
  useMessage: () => ({ success: vi.fn(), error: vi.fn(), warning: vi.fn(), info: vi.fn() }),
}));

const originalAdapter = client.instance.defaults.adapter;
let wrapper: VueWrapper | undefined;
let queryClient: QueryClient;
let pinia: Pinia;

afterEach(() => {
  wrapper?.unmount();
  wrapper = undefined;
  queryClient?.clear();
  if (pinia) disposePinia(pinia);
  client.instance.defaults.adapter = originalAdapter;
});

function okResponse(config: InternalAxiosRequestConfig, item: unknown) {
  return { config, data: { item }, status: 200, statusText: 'OK', headers: {} };
}

describe('JS 管理页 --skip-js 启动恢复提示', () => {
  it('startupSkipped 为 true 时展示安全启动提示，并允许一键加载恢复', async () => {
    let skipped = true;
    let reloadCalls = 0;

    client.instance.defaults.adapter = async config => {
      const path = new URL(config.url!, 'http://local').pathname;
      if (path.endsWith('/js/status')) {
        return okResponse(config, { status: true, startupSkipped: skipped });
      }
      if (path.endsWith('/js/reload') && config.method === 'post') {
        reloadCalls++;
        skipped = false;
        return okResponse(config, { success: true });
      }
      if (path.endsWith('/js/record')) {
        return okResponse(config, { outputs: [] });
      }
      return okResponse(config, {});
    };

    pinia = createPinia();
    useAuthStore(pinia).setAccessToken('skip-js-token');
    queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    wrapper = mount(JsPage, {
      global: {
        plugins: [pinia, [VueQueryPlugin, { queryClient }]],
        stubs: {
          PageHeader: { template: '<div><slot /></div>' },
          JsListView: { template: '<div />' },
          JsConfigView: { template: '<div />' },
          JsDataView: { template: '<div />' },
          FeatureDisabledState: { template: '<div />' },
        },
      },
    });

    await vi.waitFor(() => {
      expect(wrapper!.text()).toContain('本次启动已跳过 JS 自动加载（--skip-js）');
    });

    const loadNowBtn = wrapper.findAll('button').find(btn => btn.text().includes('立即加载 JS'));
    expect(loadNowBtn).toBeDefined();
    await loadNowBtn!.trigger('click');

    await vi.waitFor(() => {
      expect(reloadCalls).toBe(1);
      expect(wrapper!.text()).not.toContain('本次启动已跳过 JS 自动加载（--skip-js）');
    });
  });
});
