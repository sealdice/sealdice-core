import { defineStore } from 'pinia';
import { computed, shallowRef } from 'vue';

const accessTokenStorageKey = 'token';
const storage = typeof window === 'undefined' ? undefined : window.localStorage;

function readTokenFromStorage(): string {
  try {
    return storage?.getItem(accessTokenStorageKey)?.trim() ?? '';
  } catch {
    return '';
  }
}

function writeTokenToStorage(token: string): void {
  try {
    if (token) {
      storage?.setItem(accessTokenStorageKey, token);
    } else {
      storage?.removeItem(accessTokenStorageKey);
    }
  } catch {
    // 本地存储失败时只影响持久化，不阻断当前会话。
  }
}

export const useAuthStore = defineStore('auth', () => {
  // 确认登录方式并验证持久化令牌后，才能让管理页面和实时通道使用它。
  const token = shallowRef('');
  const isInitializing = shallowRef(true);
  const hasAccessToken = computed(() => token.value !== '');
  const needsUnlock = computed(() => !isInitializing.value && !hasAccessToken.value);

  function currentAccessToken(): string {
    return token.value;
  }

  function setAccessToken(nextToken: string): void {
    const normalized = nextToken.trim();
    token.value = normalized;
    writeTokenToStorage(normalized);
  }

  function clearAccessToken(): void {
    setAccessToken('');
  }

  function finishInitialization(): void {
    isInitializing.value = false;
  }

  return {
    token,
    isInitializing,
    hasAccessToken,
    needsUnlock,
    readTokenFromStorage,
    currentAccessToken,
    setAccessToken,
    clearAccessToken,
    finishInitialization,
  };
});
