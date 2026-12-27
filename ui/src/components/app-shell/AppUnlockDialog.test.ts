// @vitest-environment happy-dom
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils';
import { QueryClient, VueQueryPlugin } from '@tanstack/vue-query';
import { type AxiosAdapter, AxiosError, type InternalAxiosRequestConfig } from 'axios';
import { NMessageProvider } from 'naive-ui';
import { client, type LoginSaltResponse, setupApiClient } from '@/api';
import { passwordHash } from '@/features/auth/crypto';
import { useAuthStore } from '@/features/auth/store';
import { appPinia } from '@/pinia';
import AppUnlockDialog from './AppUnlockDialog.vue';

const auth = useAuthStore(appPinia);
const originalAdapter = client.getConfig().adapter;
const globalError = vi.fn();
const salt = 'login-test-salt';
const saltPath = '/sd-api/v2/base/login/salt';
const loginPath = '/sd-api/v2/base/login';
const verifyPath = '/sd-api/v2/config/advanced';
const requests: InternalAxiosRequestConfig[] = [];
let mode: LoginSaltResponse['mode'];
let wrapper: VueWrapper;
let dispose: () => void;
let failStatus: number | 'offline';

beforeEach(() => {
  auth.clearAccessToken();
  auth.isInitializing = true;
  requests.length = 0;
  failStatus = 0;
  globalError.mockClear();
  dispose = setupApiClient(globalError);
  const adapter: AxiosAdapter = async config => {
    requests.push(config);
    if (failStatus === 'offline') {
      failStatus = 0;
      throw new AxiosError('offline', 'ERR_NETWORK', config);
    }
    const path = new URL(config.url!, window.location.origin).pathname;
    const status = failStatus || 200;
    const item = path === saltPath ? { salt, mode } : { token: 'issued-token' };
    const response = { status, config, headers: {}, statusText: 'test', data: { item } };
    if (failStatus) {
      failStatus = 0;
      throw new AxiosError('test', 'ERR_BAD_RESPONSE', config, undefined, response);
    }
    return response;
  };
  client.setConfig({ adapter });
});

afterEach(() => {
  wrapper?.unmount();
  dispose();
  auth.clearAccessToken();
  client.setConfig({ adapter: originalAdapter });
});

async function openLogin(initialMode: LoginSaltResponse['mode']) {
  mode = initialMode;
  wrapper = mount(NMessageProvider, {
    slots: { default: AppUnlockDialog },
    global: { plugins: [appPinia, [VueQueryPlugin, { queryClient: new QueryClient() }]] },
  });
  await flushPromises();
}

function paths() {
  return requests.map(request => new URL(request.url!, window.location.origin).pathname);
}

it('未设密码时清理旧令牌，只在两次非空输入一致后提交设密摘要', async () => {
  localStorage.setItem('token', 'old-token');
  await openLogin('setup');
  expect(localStorage.getItem('token')).toBeNull();
  expect(auth.hasAccessToken).toBe(false);
  expect(wrapper.text()).toContain('设置 UI 密码');
  const [password, confirmation] = wrapper.findAll('input');
  const form = wrapper.get('form');
  await password!.setValue('  ');
  await form.trigger('submit');
  expect(wrapper.get('[role="alert"]').text()).toContain('不能为空');
  await password!.setValue('新密码');
  await confirmation!.setValue('不同密码');
  await form.trigger('submit');
  expect(wrapper.get('[role="alert"]').text()).toContain('不一致');
  expect(paths()).toEqual([saltPath]);
  await confirmation!.setValue('新密码');
  await form.trigger('submit');
  await form.trigger('submit');
  await vi.waitFor(() => expect(auth.token).toBe('issued-token'));
  expect(paths()).toEqual([saltPath, loginPath]);
  expect(JSON.parse(requests[1]!.data)).toEqual({
    password: await passwordHash(salt, '新密码'),
    setupPassword: true,
  });
});

it('另一界面已完成设密时重新读取状态，切换为单密码登录', async () => {
  await openLogin('setup');
  for (const input of wrapper.findAll('input')) await input.setValue('first');
  mode = 'password';
  failStatus = 409;
  await wrapper.get('form').trigger('submit');
  await vi.waitFor(() => expect(wrapper.findAll('input')).toHaveLength(1));
  expect(auth.hasAccessToken).toBe(false);
  expect(wrapper.get('input').element.value).toBe('');
  expect(paths()).toEqual([saltPath, loginPath, saltPath]);
  await wrapper.get('input').setValue('second');
  await wrapper.get('form').trigger('submit');
  await vi.waitFor(() => expect(auth.token).toBe('issued-token'));
  expect(JSON.parse(requests[3]!.data)).toEqual({
    password: await passwordHash(salt, 'second'),
    setupPassword: false,
  });
});

it('仅后端明确允许免密时自动登录', async () => {
  await openLogin('passwordless');
  expect(paths()).toEqual([saltPath, loginPath]);
  expect(JSON.parse(requests[1]!.data)).toEqual({
    password: 'defaultSignin',
    setupPassword: false,
  });
  expect(auth.token).toBe('issued-token');
});

it('已设密码时验证已保存的令牌，不发起默认登录', async () => {
  localStorage.setItem('token', 'verified-token');
  await openLogin('password');
  expect(paths()).toEqual([saltPath, verifyPath]);
  expect(requests[1]!.headers.get('Authorization')).toBe('Bearer verified-token');
  expect(auth.token).toBe('verified-token');
});

it('登录状态读取失败不开放后台，重试后可进入设密流程', async () => {
  failStatus = 500;
  await openLogin('setup');
  expect(auth.hasAccessToken).toBe(false);
  expect(wrapper.text()).toContain('重新连接');
  await wrapper.get('button').trigger('click');
  await flushPromises();
  expect(paths()).toEqual([saltPath, saltPath]);
  expect(wrapper.findAll('input')).toHaveLength(2);
});

it('设密中断网不弹出全局离线框，恢复后可直接重试', async () => {
  await openLogin('setup');
  for (const input of wrapper.findAll('input')) await input.setValue('first');
  failStatus = 'offline';
  await wrapper.get('form').trigger('submit');
  await vi.waitFor(() => expect(wrapper.text()).toContain('连接中断'));
  expect(globalError).not.toHaveBeenCalled();
  expect(auth.hasAccessToken).toBe(false);
  await wrapper.get('form').trigger('submit');
  await vi.waitFor(() => expect(auth.token).toBe('issued-token'));
});
