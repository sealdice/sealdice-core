<template>
  <section v-if="isBusy || isInterrupted" class="js-reload-card" :class="`js-reload-card--${tone}`">
    <template v-if="isBusy">
      <div class="js-reload-card__header">
        <n-flex align="center" justify="space-between" wrap>
          <n-flex align="center" size="small">
            <n-spin size="small" />
            <n-text tag="strong" class="js-reload-card__title">
              {{ isInterrupting ? '正在处理中断' : '正在重载 JS 扩展' }}
            </n-text>
            <n-tag size="small" :type="isInterrupting ? 'warning' : 'info'" :bordered="false">
              {{ stateLabel }}
            </n-tag>
          </n-flex>
          <n-text depth="3" class="js-reload-card__elapsed">
            当前耗时 {{ formattedElapsed }}
          </n-text>
        </n-flex>
      </div>

      <n-alert
        v-if="isInterrupting"
        type="warning"
        :bordered="false"
        class="js-reload-card__alert"
      >
        已请求中断，正在等待当前操作返回。若脚本正在执行原生阻塞调用，将在操作返回后自动停止本轮加载并清理运行环境。
      </n-alert>

      <div class="js-reload-card__grid">
        <div class="js-reload-card__field">
          <span class="js-reload-card__label">当前脚本</span>
          <span class="js-reload-card__value">
            {{ status.currentScript?.name || '正在初始化运行环境与脚本列表' }}
          </span>
        </div>
        <div class="js-reload-card__field">
          <span class="js-reload-card__label">作者</span>
          <span class="js-reload-card__value">
            {{ status.currentScript?.author || '—' }}
          </span>
        </div>
        <div class="js-reload-card__field">
          <span class="js-reload-card__label">文件</span>
          <span class="js-reload-card__value js-reload-card__mono">
            {{ status.currentScript?.displayFile || status.currentScript?.filename || '—' }}
          </span>
        </div>
        <div class="js-reload-card__field">
          <span class="js-reload-card__label">加载进度</span>
          <span class="js-reload-card__value">
            {{ progressText }}
          </span>
        </div>
      </div>

      <n-flex class="js-reload-card__actions" align="center" justify="space-between" wrap>
        <n-text depth="3" class="js-reload-card__hint">
          耗时仅作状态参考，系统不会因耗时自动终止或禁用插件。
        </n-text>
        <n-flex size="small" wrap>
          <n-button size="small" secondary :disabled="isInterrupting" @click="emit('keepWaiting')">
            继续等待
          </n-button>
          <n-button
            size="small"
            type="error"
            :loading="interruptingAction || isInterrupting"
            :disabled="isTestMode || isInterrupting || !canInterrupt"
            @click="emit('interrupt')"
          >
            {{ isInterrupting ? '等待中断返回' : '中断本次重载' }}
          </n-button>
        </n-flex>
      </n-flex>
    </template>

    <template v-else-if="isInterrupted">
      <div class="js-reload-card__header">
        <n-flex align="center" justify="space-between" wrap>
          <n-flex align="center" size="small">
            <n-text tag="strong" class="js-reload-card__title">本次重载已中断</n-text>
            <n-tag size="small" type="warning" :bordered="false">
              {{ status.keepStopped ? '已保持停止' : 'JS 扩展暂时停止' }}
            </n-tag>
          </n-flex>
          <n-text v-if="status.elapsedMs > 0" depth="3" class="js-reload-card__elapsed">
            中断前耗时 {{ formattedElapsed }}
          </n-text>
        </n-flex>
      </div>

      <div class="js-reload-card__grid">
        <div class="js-reload-card__field">
          <span class="js-reload-card__label">中断位置</span>
          <n-flex align="center" size="small" wrap>
            <span class="js-reload-card__value js-reload-card__mono">
              {{ interruptedLocation }}
            </span>
            <n-tag
              v-if="isInterruptedScriptDisabled"
              size="small"
              type="success"
              :bordered="false"
            >
              已永久禁用
            </n-tag>
          </n-flex>
        </div>
        <div class="js-reload-card__field">
          <span class="js-reload-card__label">当前状态</span>
          <span class="js-reload-card__value">JS 扩展暂时停止（原有配置与插件文件均已保留）</span>
        </div>
      </div>

      <n-flex class="js-reload-card__actions" align="center" justify="space-between" wrap>
        <n-text depth="3" class="js-reload-card__hint">
          <template v-if="isInterruptedScriptDisabled">
            该脚本已永久禁用，下次正常重启不会再加载它；点击“重新加载全部”即可恢复其余 JS 扩展。
          </template>
          <template v-else>
            “跳过该脚本”仅对此次恢复生效，原有启用配置不会被修改；如果你认为这是一次卡死，请选择“禁用该脚本并重新加载”，否则下次正常重启仍会加载它。
          </template>
        </n-text>
        <n-flex size="small" wrap>
          <n-button
            v-if="status.interruptedScript?.name && !isInterruptedScriptDisabled"
            size="small"
            type="warning"
            :loading="Boolean(disablingAction) || recoveringAction"
            :disabled="isTestMode || Boolean(disablingAction) || recoveringAction"
            @click="emit('disableAndReload', status.interruptedScript.name)"
          >
            禁用该脚本并重新加载
          </n-button>
          <n-button
            v-if="status.interruptedScript?.filename && !isInterruptedScriptDisabled"
            size="small"
            type="primary"
            :loading="recoveringAction"
            :disabled="isTestMode || Boolean(disablingAction) || recoveringAction"
            @click="emit('recoverSkip', status.interruptedScript.filename)"
          >
            跳过该脚本重新加载
          </n-button>
          <n-button
            size="small"
            :secondary="!isInterruptedScriptDisabled"
            type="primary"
            :loading="recoveringAction"
            :disabled="isTestMode || Boolean(disablingAction) || recoveringAction"
            @click="emit('recoverAll')"
          >
            重新加载全部
          </n-button>
          <n-button
            v-if="!status.keepStopped"
            size="small"
            secondary
            :disabled="isTestMode || Boolean(disablingAction) || recoveringAction"
            @click="emit('keepStopped')"
          >
            保持停止
          </n-button>
        </n-flex>
      </n-flex>
    </template>
  </section>

  <n-alert
    v-else-if="isFailed"
    type="error"
    title="JS 扩展重载失败"
    class="js-reload-alert"
  >
    <p class="js-reload-card__alert-text">{{ status.error || status.message || '未知错误' }}</p>
    <n-button
      size="small"
      type="primary"
      :loading="recoveringAction"
      :disabled="isTestMode || recoveringAction"
      @click="emit('recoverAll')"
    >
      重新加载全部
    </n-button>
  </n-alert>

  <n-alert
    v-else-if="hasSkippedScripts"
    type="warning"
    title="本次恢复已临时跳过部分脚本"
    class="js-reload-alert"
  >
    <p class="js-reload-card__alert-text">
      以下脚本仅在本轮重载中被跳过，原有启用设置未被修改。若未禁用、删除或修复这些脚本，下次正常重启时仍会加载它们；如果你认为其中存在卡死脚本，请直接永久禁用。
    </p>
    <ul class="js-reload-card__skip-list">
      <li
        v-for="item in status.skippedScripts"
        :key="item.filename"
        class="js-reload-card__skip-item"
      >
        <div class="js-reload-card__skip-row">
          <span class="js-reload-card__skip-info">
            <strong>{{ item.name || item.filename }}</strong>
            <span v-if="item.author">（{{ item.author }}）</span>
            <span> — {{ item.reason }}</span>
          </span>
          <n-tag
            v-if="item.name && isScriptDisabled(item.name)"
            size="small"
            type="success"
            :bordered="false"
          >
            已永久禁用
          </n-tag>
          <n-button
            v-else-if="item.name"
            size="tiny"
            secondary
            type="warning"
            :loading="Boolean(disablingAction)"
            :disabled="isTestMode || Boolean(disablingAction) || recoveringAction"
            @click="emit('disableSkippedScript', item.name)"
          >
            永久禁用
          </n-button>
        </div>
      </li>
    </ul>
    <n-flex size="small" class="js-reload-card__skip-actions">
      <n-button
        size="small"
        type="primary"
        :loading="recoveringAction"
        :disabled="isTestMode || Boolean(disablingAction) || recoveringAction"
        @click="emit('recoverAll')"
      >
        重新加载全部
      </n-button>
    </n-flex>
  </n-alert>
</template>

<script setup lang="ts">
import { computed } from 'vue';
import { NAlert, NButton, NFlex, NSpin, NTag, NText } from 'naive-ui';
import type { JsReloadStatusView } from '@/features/js/useJsReload';

const props = defineProps<{
  status: JsReloadStatusView;
  elapsedMs: number;
  isTestMode: boolean;
  interruptingAction: boolean;
  recoveringAction: boolean;
  disablingAction?: boolean;
  disabledScriptNames?: string[];
}>();

const emit = defineEmits<{
  keepWaiting: [];
  interrupt: [];
  recoverSkip: [filename: string];
  disableAndReload: [scriptName: string];
  disableSkippedScript: [scriptName: string];
  recoverAll: [];
  keepStopped: [];
}>();

function isScriptDisabled(name: string): boolean {
  return Boolean(props.disabledScriptNames?.includes(name));
}

const isInterruptedScriptDisabled = computed(() =>
  Boolean(
    props.status.interruptedScript?.name &&
      isScriptDisabled(props.status.interruptedScript.name)
  )
);

const isInterrupting = computed(() => props.status.state === 'interrupting');
const isBusy = computed(
  () =>
    props.status.state === 'preparing' ||
    props.status.state === 'loading' ||
    props.status.state === 'interrupting'
);
const isInterrupted = computed(() => props.status.state === 'interrupted');
const isFailed = computed(() => props.status.state === 'failed');
const hasSkippedScripts = computed(
  () => props.status.state === 'completed' && props.status.skippedScripts.length > 0
);

const tone = computed(() => {
  if (isFailed.value) return 'error';
  if (isInterrupting.value || isInterrupted.value || hasSkippedScripts.value) return 'warning';
  return 'info';
});

const stateLabel = computed(() => {
  switch (props.status.state) {
    case 'preparing':
      return '准备中';
    case 'loading':
      return '执行脚本中';
    case 'interrupting':
      return '等待中断返回';
    default:
      return props.status.state;
  }
});

const canInterrupt = computed(() => {
  if (!props.status.opId) return false;
  if (props.status.state === 'preparing') return true;
  if (props.status.state === 'loading') {
    if (props.status.currentScript) {
      return Boolean(props.status.currentScript.execId && props.status.loopVersion > 0);
    }
    return true;
  }
  return false;
});

const progressText = computed(() => {
  if (props.status.state === 'preparing') {
    return '准备加载列表...';
  }
  if (props.status.totalScripts <= 0) {
    return '0 / 0';
  }
  const current = Math.max(props.status.currentIndex, props.status.loadedScripts);
  return `${Math.min(current, props.status.totalScripts)} / ${props.status.totalScripts}`;
});

const interruptedLocation = computed(() => {
  const script = props.status.interruptedScript;
  if (!script) return '准备阶段';
  const file = script.displayFile || script.filename;
  if (script.name && script.name !== file) {
    return `${script.name} (${file})`;
  }
  return file;
});

function formatDurationMs(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  const hours = Math.floor(totalSec / 3600);
  const minutes = Math.floor((totalSec % 3600) / 60);
  const seconds = totalSec % 60;
  return [hours, minutes, seconds].map(n => String(n).padStart(2, '0')).join(':');
}

const formattedElapsed = computed(() => formatDurationMs(props.elapsedMs));
</script>

<style scoped>
.js-reload-card {
  display: flex;
  flex-direction: column;
  gap: 0.85rem;
  padding: 1rem 1.1rem;
  border: 1px solid var(--sd-border);
  border-radius: var(--sd-radius-md);
  background: var(--sd-bg-elevated);
}

.js-reload-card--warning {
  border-color: color-mix(in srgb, var(--n-warning-color, #f0a020) 45%, var(--sd-border));
}

.js-reload-card--error {
  border-color: color-mix(in srgb, var(--n-error-color, #d03050) 45%, var(--sd-border));
}

.js-reload-card__title {
  font-size: 0.98rem;
  color: var(--sd-text-primary);
}

.js-reload-card__elapsed {
  font-family: var(--sd-font-code);
  font-size: 0.88rem;
}

.js-reload-card__grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
  gap: 0.65rem 1.25rem;
  padding: 0.75rem 0.9rem;
  border: 1px solid var(--sd-border-soft);
  border-radius: var(--sd-radius-sm, 6px);
  background: var(--sd-bg-elevated-soft);
}

.js-reload-card__field {
  display: flex;
  flex-direction: column;
  gap: 0.2rem;
  min-width: 0;
}

.js-reload-card__label {
  font-size: 0.78rem;
  color: var(--sd-text-muted);
}

.js-reload-card__value {
  font-size: 0.9rem;
  color: var(--sd-text-primary);
  overflow-wrap: anywhere;
}

.js-reload-card__mono {
  font-family: var(--sd-font-code);
}

.js-reload-card__hint {
  font-size: 0.82rem;
}

.js-reload-card__alert-text {
  margin: 0 0 0.5rem;
}

.js-reload-card__skip-list {
  margin: 0 0 0.75rem;
  padding-left: 1.25rem;
  font-size: 0.86rem;
}

.js-reload-card__skip-item + .js-reload-card__skip-item {
  margin-top: 0.35rem;
}

.js-reload-card__skip-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.5rem;
}

.js-reload-card__skip-info {
  overflow-wrap: anywhere;
}

.js-reload-card__skip-actions {
  margin-top: 0.25rem;
}
</style>
