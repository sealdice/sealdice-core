<template>
  <main class="unlock-page">
    <n-card class="unlock-card" role="region" aria-labelledby="unlock-title">
      <div class="unlock-heading">
        <div>
          <n-text depth="3">SealDice</n-text>
          <h1 id="unlock-title">{{ title }}</h1>
        </div>
        <img src="@/assets/haibao1.png" alt="" width="88" />
      </div>
      <form v-if="loginInfo" class="unlock-form" @submit.prevent="doUnlock">
        <n-text v-if="setupRequired" depth="2">
          请先设置密码再进入管理后台。新旧版 UI 共用此密码，请妥善保管。
        </n-text>
        <n-input
          v-model:value="password"
          type="password"
          show-password-on="click"
          :placeholder="setupRequired ? '请输入新密码' : '请输入 UI 密码'"
          :input-props="{
            'aria-label': setupRequired ? '新密码' : 'UI 密码',
            autocomplete: setupRequired ? 'new-password' : 'current-password',
          }"
          :disabled="pending"
          @input="errorText = ''"
        />
        <n-input
          v-if="setupRequired"
          v-model:value="confirmation"
          type="password"
          show-password-on="click"
          placeholder="请再次输入新密码"
          :input-props="{ 'aria-label': '确认密码', autocomplete: 'new-password' }"
          :disabled="pending"
          @input="errorText = ''"
        />
        <n-text v-if="errorText" role="alert" type="error">{{ errorText }}</n-text>
        <n-button block type="primary" attr-type="submit" :loading="pending">
          {{ setupRequired ? '设置密码并进入' : '登录' }}
        </n-button>
      </form>
      <n-button v-else-if="!pending" block type="primary" @click="initialize">重新连接</n-button>
    </n-card>
  </main>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue';
import { useMessage } from 'naive-ui';
import { ApiError } from '@/api';
import { getErrorMessage } from '@/features/auth/error';
import { useAuthSession } from '@/features/auth/useAuthSession';

const { loginInfo, setupRequired, pending, initialize, signin } = useAuthSession();
const message = useMessage();
const password = ref('');
const confirmation = ref('');
const errorText = ref('');
const title = computed(() => {
  if (!loginInfo.value) return pending.value ? '正在连接海豹核心…' : '无法获取登录状态';
  return setupRequired.value ? '设置 UI 密码' : '输入密码解锁';
});

void initialize();

async function doUnlock() {
  if (pending.value) return;
  const setup = setupRequired.value;
  if (setup && !password.value.trim()) {
    errorText.value = '密码不能为空或只包含空格';
    return;
  }
  if (setup && confirmation.value !== password.value) {
    errorText.value = '两次输入的密码不一致';
    return;
  }
  try {
    await signin(password.value);
    message.success(setup ? '密码已设置，欢迎使用海豹核心' : '登录成功，欢迎回来');
  } catch (error) {
    if (error instanceof ApiError && error.status === 0) {
      errorText.value = '连接中断，请确认海豹核心正在运行后重试';
      return;
    }
    errorText.value = getErrorMessage(error, setup ? '设置密码失败' : '登录失败');
    password.value = '';
    confirmation.value = '';
  }
}
</script>

<style scoped>
.unlock-page {
  display: grid;
  min-height: 100vh;
  place-items: center;
  padding: 1rem;
  background: var(--sd-bg-app);
}

.unlock-card {
  max-width: 25rem;
  border-radius: var(--sd-radius-lg);
}

.unlock-heading {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 1.25rem;
}

.unlock-heading h1 {
  font-size: 1.4rem;
  font-weight: 600;
}

.unlock-form {
  display: grid;
  gap: 1rem;
}
</style>
