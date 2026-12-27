import { computed, ref, shallowRef } from 'vue';
import { useQueryClient } from '@tanstack/vue-query';
import {
  ApiError,
  getSdApiV2BaseLoginSalt,
  getSdApiV2ConfigAdvanced,
  type LoginSaltResponse,
  postSdApiV2BaseLogin,
} from '@/api';
import { useAuthStore } from './store';
import { passwordHash } from './crypto';

const loginRequest = { throwOnError: true, timeout: 10_000 } as const;

// 只在未解锁时挂载。服务端决定是否需要首次设密，未验证的旧令牌不进入全局会话。
export function useAuthSession() {
  const auth = useAuthStore();
  const queryClient = useQueryClient();
  const loginInfo = shallowRef<LoginSaltResponse>();
  const pending = ref(false);
  const setupRequired = computed(() => loginInfo.value?.mode === 'setup');

  async function signinWithHash(password: string, setupPassword = false) {
    const { data } = await postSdApiV2BaseLogin({
      body: { password, setupPassword },
      ...loginRequest,
    });
    auth.setAccessToken(data.item.token);
  }

  async function initialize() {
    if (pending.value) return;
    pending.value = true;
    loginInfo.value = undefined;
    queryClient.clear();
    try {
      const { data } = await getSdApiV2BaseLoginSalt(loginRequest);
      const info = data.item;
      if (info.mode === 'setup') {
        auth.clearAccessToken();
        loginInfo.value = info;
        return;
      }

      const storedToken = auth.readTokenFromStorage();
      if (storedToken) {
        try {
          await getSdApiV2ConfigAdvanced({
            headers: { Authorization: `Bearer ${storedToken}` },
            ...loginRequest,
          });
          auth.setAccessToken(auth.currentAccessToken() || storedToken);
          return;
        } catch (error) {
          if (!(error instanceof ApiError && error.status === 401)) throw error;
          auth.clearAccessToken();
        }
      }
      if (info.mode === 'passwordless') {
        await signinWithHash('defaultSignin');
      } else {
        loginInfo.value = info;
      }
    } catch {
      // 网络或服务异常时保留重试入口，不能将获取状态失败视为允许免密登录。
      loginInfo.value = undefined;
    } finally {
      pending.value = false;
      auth.finishInitialization();
    }
  }

  async function signin(password: string) {
    const info = loginInfo.value;
    if (!info || pending.value) return;
    pending.value = true;
    try {
      const hash = await passwordHash(info.salt, password);
      await signinWithHash(hash, info.mode === 'setup');
    } catch (error) {
      // 另一页面已完成设置，或后端重启后重新要求设置密码。
      if (error instanceof ApiError && [403, 409].includes(error.status)) {
        pending.value = false;
        await initialize();
      }
      throw error;
    } finally {
      pending.value = false;
    }
  }

  return { loginInfo, setupRequired, pending, initialize, signin };
}
