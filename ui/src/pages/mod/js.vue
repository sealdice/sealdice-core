<template>
  <main class="js-page sd-page-flow">
    <PageHeader title="JS 扩展">
      <n-flex align="center" justify="space-between" wrap>
        <n-flex align="center" size="small">
          <n-text depth="3">启用 JS 扩展</n-text>
          <n-switch
            :value="jsEnable"
            :disabled="isTestMode"
            :loading="jsSwitchBusy"
            aria-label="启用 JS 扩展"
            @update:value="handleJsEnableToggle"
          />
        </n-flex>
        <n-button v-show="jsEnable" type="primary" :disabled="isTestMode" @click="handleReload">
          <template #icon>
            <n-icon><i-tabler-refresh /></n-icon>
          </template>
          重载 JS
        </n-button>
      </n-flex>
    </PageHeader>

    <n-alert
      v-if="jsEnable && startupSkipped"
      type="warning"
      title="本次启动已跳过 JS 自动加载（--skip-js）"
      class="js-startup-skip-alert"
    >
      <p class="js-startup-skip-text">
        当前仅完成了脚本列表发现，尚未执行任何 JS 扩展；原有的启用设置与插件配置均已保留。
        你可以在下方插件列表中手动禁用或移除异常脚本，完成后点击「立即加载 JS」恢复运行；下次不携带
        <code>--skip-js</code> 启动将恢复默认自动加载。
      </p>
      <n-flex size="small" class="js-startup-skip-actions">
        <n-button
          type="primary"
          size="small"
          :disabled="isTestMode"
          @click="handleReload"
        >
          立即加载 JS
        </n-button>
      </n-flex>
    </n-alert>

    <template v-if="jsEnable">
      <n-tabs v-model:value="tab" justify-content="space-evenly" class="js-tabs">
        <n-tab-pane tab="控制台" name="console">
          <section class="js-console-grid">
            <section class="js-panel js-editor-panel">
              <header class="js-panel-header">
                <n-flex align="center" justify="space-between" wrap>
                  <n-text class="js-panel-title">JS 扩展执行环境</n-text>
                  <n-button
                    type="primary"
                    secondary
                    :disabled="!jsEnable || jsRunning || startupSkipped || isTestMode"
                    @click="doExecute"
                  >
                    <template #icon
                      ><n-icon><i-tabler-player-play /></n-icon
                    ></template>
                    执行代码
                  </n-button>
                </n-flex>
              </header>

              <div class="js-panel-body js-editor-body">
                <CodeMirror
                  v-if="editorReady"
                  v-model="code"
                  class="js-editor"
                  :extensions="editorExtensions as never[]"
                  :dark="editorDark"
                  :wrap="true"
                />
                <n-skeleton v-else text :repeat="8" />
              </div>

              <footer class="js-panel-footer">
                <n-text type="warning" tag="p" class="js-console-tip">
                  {{
                    startupSkipped
                      ? '本次启动通过 --skip-js 跳过了 JS 自动加载，请先点击「立即加载 JS」或「重载 JS」后再执行代码'
                      : '注意：延迟执行的代码，其输出不会立即出现'
                  }}
                </n-text>
              </footer>
            </section>

            <section class="js-panel js-output-panel">
              <header class="js-panel-header">
                <n-flex align="center" justify="space-between" wrap>
                  <div class="js-panel-heading">
                    <n-text class="js-panel-title">运行日志</n-text>
                  </div>
                  <n-button secondary :disabled="!jsLines.length" @click="clearLogs">
                    <template #icon
                      ><n-icon><i-tabler-trash /></n-icon
                    ></template>
                    清空日志
                  </n-button>
                </n-flex>
              </header>

              <div class="js-panel-body js-output-body">
                <n-log ref="logRef" class="js-output-log" :lines="jsLines" :rows="24" trim />
              </div>
            </section>
          </section>
        </n-tab-pane>

        <n-tab-pane tab="插件列表" name="list">
          <JsListView @mark-need-reload="handleMarkNeedReload" />
        </n-tab-pane>

        <n-tab-pane tab="插件设置" name="config" display-directive="show:lazy">
          <JsConfigView />
        </n-tab-pane>

        <n-tab-pane tab="数据管理" name="data">
          <JsDataView />
        </n-tab-pane>
      </n-tabs>
    </template>
    <template v-else>
      <FeatureDisabledState
        title="JS 扩展已关闭"
        description="启用后可管理 JS 扩展环境，以及插件列表、插件设置和数据。"
      />
    </template>
  </main>
</template>

<script setup lang="tsx">
import {
  computed,
  defineAsyncComponent,
  nextTick,
  onBeforeUnmount,
  onMounted,
  ref,
  shallowRef,
  watch,
} from 'vue';
import { useQuery, useQueryClient } from '@tanstack/vue-query';
import {
  NAlert,
  NButton,
  NFlex,
  NIcon,
  NLog,
  NTabs,
  NTabPane,
  NText,
  NSwitch,
  useMessage,
  type LogInst,
} from 'naive-ui';
import {
  getSdApiV2JsConfigsQueryKey,
  getSdApiV2JsListQueryKey,
  getSdApiV2JsRecord,
  getSdApiV2JsStatusOptions,
  postSdApiV2JsExecute,
  postSdApiV2JsReload,
  postSdApiV2JsShutdown,
} from '@/api';
import FeatureDisabledState from '@/components/shared/FeatureDisabledState.vue';
import PageHeader from '@/components/shared/PageHeader.vue';

import { usePendingReload } from '@/features/unsavedChanges';
import { useUnsavedChangesStore } from '@/features/unsavedChanges/store';
import {
  getTestModeBlockMessage,
  isTestModeApiError,
  useTestMode,
} from '@/features/testMode/state';
import JsListView from '@/components/js/JsListView.vue';
import JsConfigView from '@/components/js/JsConfigView.vue';
import JsDataView from '@/components/js/JsDataView.vue';
import { useThemeStore } from '@/features/theme/store';
import { notifyError } from '@/features/feedback/notifyError';
import { storeToRefs } from 'pinia';
import { useAuthStore } from '@/features/auth/store';
const { hasAccessToken } = storeToRefs(useAuthStore());

const CodeMirror = defineAsyncComponent(() => import('vue-codemirror6'));

// JS 扩展页分为四个工作区：
// list 管理脚本文件，config 管理插件配置，data 管理插件 KV 存储，
// console 用于临时执行代码和查看输出。
const message = useMessage();
const queryClient = useQueryClient();
const { isTestMode } = useTestMode();
const tab = ref<string>('list');

const defaultText = [
  '// 学习制作可以看这里：https://github.com/sealdice/javascript/tree/main/examples',
  '// 下载插件可以看这里：https://github.com/sealdice/javascript/tree/main/scripts',
  '// 使用 TypeScript，编写更容易 https://github.com/sealdice/javascript/tree/main/examples_ts',
  '// 目前可用于：创建自定义指令，自定义 COC 房规，发送网络请求，读写本地数据',
  '',
  "console.log('这是测试控制台');",
  "console.log('可以这样来查看变量详情：');",
  'console.log(Object.keys(seal));',
  "console.log('更多内容正在制作中...')",
  "console.log('注意：测试版！API 仍然可能发生重大变化！')",
  '// 写在这里的所有变量都是临时变量，如果你希望全局变量，使用 globalThis',
  '// 但是注意，全局变量在进程关闭后失效，想保存状态请存入硬盘。',
  'globalThis._test = 123;',
  '',
  "let ext = seal.ext.find('test');",
  'if (!ext) {',
  "  ext = seal.ext.new('test', '木落', '1.0.0');",
  '  seal.ext.register(ext);',
  '}',
];

const code = ref<string>(defaultText.join('\n'));

const jsLines = ref<string[]>([]);
const jsRunning = ref(false);
const jsEnable = ref(false);
const startupSkipped = computed(() => statusQuery.data.value?.item?.startupSkipped === true);
const jsSwitchBusy = ref(false);
const needReload = ref(false);
const unsavedChanges = useUnsavedChangesStore();
const logRef = ref<LogInst | null>(null);
const editorBaseExtensions = shallowRef<unknown[]>([]);
const editorDarkTheme = shallowRef<unknown | null>(null);
const { resolvedTheme } = storeToRefs(useThemeStore());
const editorReady = computed(() => editorBaseExtensions.value.length > 0);
const editorDark = computed(() => resolvedTheme.value === 'dark');
const editorExtensions = computed(() => {
  if (!editorBaseExtensions.value.length) return [];
  if (editorDark.value && editorDarkTheme.value) {
    return [...editorBaseExtensions.value, editorDarkTheme.value];
  }
  return [...editorBaseExtensions.value];
});

// JS 总开关状态来自后端；切换时通过 reload/shutdown 表达实际语义，
// 而不是只在前端改开关显示。
const statusQuery = useQuery({
  ...getSdApiV2JsStatusOptions(),
  enabled: hasAccessToken,
});

let recordTimer: ReturnType<typeof setInterval> | null = null;

watch(
  () => statusQuery.data.value?.item?.status,
  status => {
    jsEnable.value = status === true;
  },
  { immediate: true }
);

function appendLogLines(lines: string[]) {
  const cleaned = lines.filter(Boolean);
  if (!cleaned.length) return;
  jsLines.value.push(...cleaned);
}

function appendLogLine(line: string) {
  appendLogLines([line]);
}

function appendExecutionSeparator() {
  const stamp = new Date().toLocaleString('zh-CN', { hour12: false });
  appendLogLine(`======= ${stamp} =======`);
}

function clearLogs() {
  jsLines.value = [];
}

async function doExecute() {
  if (!code.value.trim()) return;
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  jsRunning.value = true;
  appendExecutionSeparator();
  try {
    const { data } = await postSdApiV2JsExecute({
      body: { value: code.value },
      throwOnError: true,
    });
    const item = data.item;
    if (item.outputs?.length) {
      appendLogLines(item.outputs);
    }
    if (item.err) {
      appendLogLine(`[Error] ${item.err}`);
    } else if (item.ret !== undefined && item.ret !== null) {
      appendLogLine(String(item.ret));
    }
  } catch (error) {
    if (isTestModeApiError(error)) {
      appendLogLine(`[Error] ${getTestModeBlockMessage(error)}`);
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    appendLogLine('[Error] 执行失败');
    notifyError(error, message, '执行失败');
  } finally {
    jsRunning.value = false;
  }
}

function startRecordPolling() {
  if (recordTimer) clearInterval(recordTimer);
  recordTimer = setInterval(async () => {
    try {
      const { data } = await getSdApiV2JsRecord({ throwOnError: true });
      appendLogLines(data.item.outputs ?? []);
    } catch {
      // ignore polling errors
    }
  }, 3000);
}

async function handleReload(): Promise<boolean> {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return false;
  }
  try {
    await postSdApiV2JsReload({ throwOnError: true });
    message.success('已重载');
    needReload.value = false;
    await Promise.all([
      statusQuery.refetch(),
      // 重载后后端才扫描到刚上传/删除的脚本，必须让列表重新请求。
      queryClient.invalidateQueries({ queryKey: getSdApiV2JsListQueryKey() }),
      queryClient.invalidateQueries({ queryKey: getSdApiV2JsConfigsQueryKey() }),
    ]);
    return true;
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return false;
    }
    notifyError(error, message, '重载失败');
    await statusQuery.refetch();
    return false;
  }
}

async function handleShutdown(): Promise<boolean> {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return false;
  }
  try {
    await postSdApiV2JsShutdown({ throwOnError: true });
    jsLines.value = [];
    jsEnable.value = false;
    message.success('已关闭 JS 支持');
    await statusQuery.refetch();
    return true;
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return false;
    }
    notifyError(error, message, '关闭失败');
    await statusQuery.refetch();
    return false;
  }
}

async function handleJsEnableToggle(value: boolean) {
  if (value === jsEnable.value || jsSwitchBusy.value) return;
  if (!value && !(await unsavedChanges.confirmDiscard())) return;
  jsSwitchBusy.value = true;
  try {
    if (value) {
      await handleReload();
    } else {
      await handleShutdown();
    }
  } finally {
    jsSwitchBusy.value = false;
  }
}

function handleMarkNeedReload() {
  needReload.value = true;
}

usePendingReload('js-reload', {
  label: 'JS 扩展',
  pending: needReload,
  reload: handleReload,
  canReload: computed(() => !isTestMode.value),
  actionText: '重载 JS',
});

async function loadEditorExtensions() {
  // CodeMirror 体积较大，仅进入 console tab 时加载，避免拖慢 JS 管理页首屏。
  if (editorBaseExtensions.value.length) return;
  const [{ basicSetup }, { oneDark }, { javascript }] = await Promise.all([
    import('codemirror'),
    import('@codemirror/theme-one-dark'),
    import('@codemirror/lang-javascript'),
  ]);
  editorBaseExtensions.value = [basicSetup, javascript()];
  editorDarkTheme.value = oneDark;
}

watch(
  tab,
  value => {
    if (value === 'console') {
      void loadEditorExtensions();
    }
  },
  { immediate: true }
);

watch(
  () => jsLines.value.length,
  async () => {
    await nextTick();
    logRef.value?.scrollTo({ position: 'bottom', silent: true });
  }
);

onMounted(async () => {
  startRecordPolling();
});

onBeforeUnmount(() => {
  if (recordTimer) clearInterval(recordTimer);
});
</script>

<style scoped>
.js-startup-skip-alert {
  margin-bottom: 0.25rem;
}

.js-startup-skip-text {
  margin: 0 0 0.6rem;
}

.js-startup-skip-actions {
  margin-top: 0.25rem;
}

.js-console-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 0.92fr);
  gap: 1.25rem;
  align-items: stretch;
}

.js-panel {
  display: flex;
  min-height: 36rem;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--sd-border);
  border-radius: var(--sd-radius-md);
  background: var(--sd-bg-elevated);
}

.js-panel-header {
  padding: 0.9rem 1rem;
  border-bottom: 1px solid var(--sd-border-soft);
  background: var(--sd-bg-elevated-soft);
}

.js-panel-heading {
  display: flex;
  min-width: 0;
  flex-direction: column;
  gap: 0.1rem;
}

.js-panel-title {
  font-size: 0.97rem;
  font-weight: 700;
  letter-spacing: 0.02em;
  color: var(--sd-text-primary);
}

.js-panel-body {
  display: flex;
  min-height: 0;
  flex: 1;
}

.js-editor-body,
.js-output-body {
  padding: 0.85rem;
}

.js-editor-section {
  min-width: auto;
}

.js-editor {
  width: 100%;
  min-height: 100%;
  border: 1px solid var(--sd-border-soft);
  border-radius: var(--sd-radius-md);
  background: var(--sd-bg-page);
}

.js-editor :deep(.cm-editor) {
  min-height: 100%;
  color: var(--sd-text-primary);
  background: var(--sd-bg-page);
  font-family: var(--sd-font-code);
}

.js-editor :deep(.cm-scroller) {
  font-family: var(--sd-font-code);
}

.js-editor :deep(.cm-content),
.js-editor :deep(.cm-gutters) {
  font-family: var(--sd-font-code);
}

.js-editor :deep(.cm-gutters) {
  color: var(--sd-text-muted);
  background: var(--sd-bg-elevated-soft);
  background: color-mix(in srgb, var(--sd-bg-elevated-soft), var(--sd-bg-page) 25%);
  border-right: 1px solid var(--sd-border-soft);
}

.js-editor :deep(.cm-activeLine),
.js-editor :deep(.cm-activeLineGutter) {
  background: var(--sd-bg-hover);
}

.js-editor :deep(.cm-selectionBackground),
.js-editor :deep(.cm-content ::selection) {
  background: var(--sd-bg-selected);
}

.js-editor :deep(.cm-cursor),
.js-editor :deep(.cm-dropCursor) {
  border-left-color: var(--sd-text-primary);
}

.js-console-tip {
  margin: 0;
  padding: 0;
}

.js-output-log {
  width: 100%;
  min-height: 100%;
  border: 1px solid var(--sd-border-soft);
  border-radius: var(--sd-radius-md);
  background: var(--sd-bg-page);
  font-family: var(--sd-font-code);
}

.js-output-log :deep(.n-log) {
  background: transparent;
}

.js-output-log :deep(.n-scrollbar-container) {
  border-radius: var(--sd-radius-md);
}

.js-output-log :deep(.n-log-line) {
  color: var(--sd-text-primary);
}

.js-panel-footer {
  padding: 0 1rem 0.95rem;
}

@media (max-width: 960px) {
  .js-console-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .js-panel {
    min-height: 28rem;
  }

  .js-panel-header :deep(.n-flex) {
    align-items: flex-start;
  }
}

@media (max-width: 640px) {
  .js-page {
    padding: 0;
  }

  .js-panel-header :deep(.n-flex) {
    flex-wrap: wrap;
    gap: 0.75rem;
  }
}
</style>
