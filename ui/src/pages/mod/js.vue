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
        <n-button
          v-show="jsEnable"
          type="primary"
          :loading="reloadBusy || reloadingAction"
          :disabled="isTestMode || reloadBusy || reloadingAction || recoveringAction || disablingAction"
          @click="handleReload"
        >
          <template #icon>
            <n-icon><i-tabler-refresh /></n-icon>
          </template>
          重载 JS
        </n-button>
      </n-flex>
    </PageHeader>

    <JsReloadStatusCard
      :status="reloadStatus"
      :elapsed-ms="reloadElapsedMs"
      :is-test-mode="isTestMode"
      :interrupting-action="interruptingAction"
      :recovering-action="recoveringAction"
      :disabling-action="disablingAction"
      :disabled-script-names="disabledSkippedNames"
      @keep-waiting="handleKeepWaiting"
      @interrupt="handleRequestInterrupt"
      @recover-skip="handleRecoverSkip"
      @disable-and-reload="handleDisableAndReload"
      @disable-skipped-script="handleDisableSkippedScript"
      @recover-all="handleRecoverAll"
      @keep-stopped="handleKeepStopped"
    />

    <template v-if="jsEnable || reloadInterrupted">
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
                    :disabled="!jsEnable || jsRunning || reloadBusy || reloadInterrupted || isTestMode"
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
                  注意：延迟执行的代码，其输出不会立即出现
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
  NButton,
  NFlex,
  NIcon,
  NLog,
  NTabs,
  NTabPane,
  NText,
  NSwitch,
  useDialog,
  useMessage,
  type LogInst,
} from 'naive-ui';
import {
  getSdApiV2JsConfigsQueryKey,
  getSdApiV2JsListQueryKey,
  getSdApiV2JsRecord,
  getSdApiV2JsStatusOptions,
  postSdApiV2JsDisable,
  postSdApiV2JsExecute,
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
import JsReloadStatusCard from '@/components/js/JsReloadStatusCard.vue';
import { isReloadBusyState, useJsReload, type JsInterruptTarget } from '@/features/js/useJsReload';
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
const dialog = useDialog();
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
const jsSwitchBusy = ref(false);
const disablingAction = ref(false);
const disabledSkippedNames = ref<string[]>([]);
const suppressInterruptToast = ref(false);
const autoRecoveringOpId = ref<string | null>(null);
const pendingDisableReload = ref<{ opId: string; scriptName: string } | null>(null);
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

async function refreshJsQueries() {
  await Promise.all([
    statusQuery.refetch(),
    queryClient.invalidateQueries({ queryKey: getSdApiV2JsListQueryKey() }),
    queryClient.invalidateQueries({ queryKey: getSdApiV2JsConfigsQueryKey() }),
  ]);
}

const {
  status: reloadStatus,
  elapsedMs: reloadElapsedMs,
  isBusy: reloadBusy,
  isInterrupted: reloadInterrupted,
  reloadingAction,
  interruptingAction,
  recoveringAction,
  reload: runJsReload,
  interrupt: sendJsInterrupt,
  recover: runJsRecover,
  fetchStatus: fetchReloadStatus,
} = useJsReload({
  enabled: hasAccessToken,
  onSettled: async () => {
    await refreshJsQueries();
  },
});

let recordTimer: ReturnType<typeof setInterval> | null = null;

watch(
  () => reloadBusy.value,
  busy => {
    if (busy) {
      disabledSkippedNames.value = [];
    }
  }
);

watch(
  () => [reloadStatus.value.state, reloadStatus.value.opId] as const,
  ([state, opId]) => {
    const pending = pendingDisableReload.value;
    if (!pending) return;
    if (pending.opId && opId && opId !== pending.opId) {
      pendingDisableReload.value = null;
      disablingAction.value = false;
      return;
    }
    if (state === 'interrupted') {
      void triggerPendingDisableReload();
    } else if (state === 'completed' || state === 'failed' || state === 'idle') {
      pendingDisableReload.value = null;
      disablingAction.value = false;
    }
  }
);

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
    const item = await runJsReload();
    if (item.testMode) {
      message.warning('展示模式不支持该操作');
      return false;
    }
    if (item.interrupted) {
      const handledByAutoRecover =
        Boolean(item.opId && autoRecoveringOpId.value === item.opId) ||
        Boolean(pendingDisableReload.value) ||
        suppressInterruptToast.value;
      if (!handledByAutoRecover) {
        message.warning(item.message || '本次重载已中断，JS 扩展暂时停止');
      }
      if (item.opId && autoRecoveringOpId.value === item.opId) {
        autoRecoveringOpId.value = null;
      }
      await refreshJsQueries();
      return false;
    }
    message.success('已重载');
    needReload.value = false;
    await refreshJsQueries();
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

function handleKeepWaiting() {
  message.info('已继续等待当前脚本加载，系统不会自动中止');
}

async function runRecoverAllWithRetry() {
  const maxAttempts = 4;
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    try {
      return await runJsRecover('reload_all');
    } catch (error) {
      const msg = error instanceof Error ? error.message : String(error);
      const isBusyRetryable =
        attempt < maxAttempts - 1 && (msg.includes('正在重载中') || msg.includes('400'));
      if (!isBusyRetryable) {
        throw error;
      }
      await new Promise(resolve => setTimeout(resolve, 120));
    }
  }
  return await runJsRecover('reload_all');
}

async function triggerPendingDisableReload(explicitPending?: {
  opId: string;
  scriptName: string;
}) {
  const pending = explicitPending ?? pendingDisableReload.value;
  if (!pending) return;
  pendingDisableReload.value = null;
  disablingAction.value = true;
  try {
    const item = await runRecoverAllWithRetry();
    if (item.testMode) {
      message.warning('展示模式不支持该操作');
      return;
    }
    if (item.interrupted) {
      if (!pendingDisableReload.value && !suppressInterruptToast.value) {
        message.warning(
          item.message ||
            `已永久禁用「${pending.scriptName}」，但继续加载后续脚本时再次被中断，JS 扩展暂时停止`
        );
      }
      await refreshJsQueries();
      return;
    }
    message.success(`已永久禁用「${pending.scriptName}」并继续加载其余 JS 扩展`);
    needReload.value = false;
    await refreshJsQueries();
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '继续加载其余脚本失败');
    await refreshJsQueries();
  } finally {
    disablingAction.value = false;
  }
}

function handleRequestInterrupt() {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  // 在弹窗打开瞬间冻结目标脚本与三元组，防止弹窗期间轮询切换脚本导致绕过后端 409 校验并误禁下一脚本。
  const snap = reloadStatus.value;
  const frozenTarget: JsInterruptTarget = {
    opId: snap.opId,
    execId: snap.currentScript?.execId || undefined,
    loopVersion: snap.loopVersion || undefined,
  };
  const targetScriptName = snap.currentScript?.name || '';
  const targetDisplayFile =
    snap.currentScript?.displayFile || snap.currentScript?.filename || targetScriptName;
  const dialogBusy = ref(false);
  let stopBusyWatch: (() => void) | null = null;

  const d = dialog.warning({
    title: '确认中断本次重载',
    onAfterLeave: () => {
      stopBusyWatch?.();
      stopBusyWatch = null;
    },
    content: () => (
      <NFlex vertical size={8}>
        <p style={{ margin: 0, lineHeight: 1.6 }}>
          中断将停止当前脚本
          {targetDisplayFile ? (
            <>
              {' '}
              <NText strong>{targetDisplayFile}</NText>{' '}
            </>
          ) : null}
          ，并结束本轮 JS 扩展加载。若选择“仅中断”，已加载的 JS
          扩展将暂时停止运行，原有配置不会被删除。
        </p>
        <p style={{ margin: 0, lineHeight: 1.6 }}>
          <NText type="warning" strong>
            如果你认为这是一次卡死，请直接选择“禁用问题脚本”——系统将永久禁用该脚本，并在清理后自动继续加载其余脚本。
          </NText>
          若未禁用该脚本，下次正常重启仍会加载它。
        </p>
      </NFlex>
    ),
    action: () => (
      <NFlex justify="end" size="small" wrap>
        <NButton
          size="small"
          disabled={dialogBusy.value}
          onClick={() => {
            stopBusyWatch?.();
            stopBusyWatch = null;
            d.destroy();
          }}
        >
          继续等待
        </NButton>
        <NButton
          size="small"
          secondary
          type="warning"
          loading={dialogBusy.value}
          disabled={dialogBusy.value}
          onClick={async () => {
            dialogBusy.value = true;
            try {
              const res = await sendJsInterrupt(frozenTarget);
              if (res.testMode) {
                message.warning('展示模式不支持该操作');
                stopBusyWatch?.();
                stopBusyWatch = null;
                d.destroy();
                return;
              }
              message.info(res.message || '已请求中断，正在等待当前操作返回');
              stopBusyWatch?.();
              stopBusyWatch = null;
              d.destroy();
            } catch (error) {
              if (isTestModeApiError(error)) {
                message.warning(getTestModeBlockMessage(error));
              } else {
                notifyError(error, message, '发送中断请求失败');
                await fetchReloadStatus(true);
              }
              stopBusyWatch?.();
              stopBusyWatch = null;
              d.destroy();
            } finally {
              dialogBusy.value = false;
            }
          }}
        >
          仅中断
        </NButton>
        <NButton
          size="small"
          type="warning"
          loading={dialogBusy.value}
          disabled={dialogBusy.value || !targetScriptName}
          onClick={async () => {
            if (!targetScriptName) return;
            const interruptedOpId = frozenTarget.opId;
            let handoffToAutoReload = false;
            let interruptSent = false;
            dialogBusy.value = true;
            disablingAction.value = true;
            suppressInterruptToast.value = true;
            autoRecoveringOpId.value = interruptedOpId || null;
            try {
              const res = await sendJsInterrupt(frozenTarget);
              if (res.testMode) {
                message.warning('展示模式不支持该操作');
                stopBusyWatch?.();
                stopBusyWatch = null;
                d.destroy();
                return;
              }
              interruptSent = true;
              await postSdApiV2JsDisable({
                body: { name: targetScriptName },
                throwOnError: true,
              });
              if (!disabledSkippedNames.value.includes(targetScriptName)) {
                disabledSkippedNames.value = [...disabledSkippedNames.value, targetScriptName];
              }
              await fetchReloadStatus(true);
              await refreshJsQueries();
              stopBusyWatch?.();
              stopBusyWatch = null;
              d.destroy();
              const curState = reloadStatus.value.state;
              if (curState === 'interrupted') {
                handoffToAutoReload = true;
                void triggerPendingDisableReload({
                  opId: interruptedOpId,
                  scriptName: targetScriptName,
                });
              } else if (isReloadBusyState(curState)) {
                handoffToAutoReload = true;
                pendingDisableReload.value = {
                  opId: interruptedOpId,
                  scriptName: targetScriptName,
                };
                message.info(
                  `已永久禁用「${targetScriptName}」，中断完成后将自动继续加载其余脚本`
                );
              } else {
                autoRecoveringOpId.value = null;
                message.info(`已永久禁用「${targetScriptName}」，本轮重载已结束`);
              }
            } catch (error) {
              pendingDisableReload.value = null;
              autoRecoveringOpId.value = null;
              if (isTestModeApiError(error)) {
                message.warning(getTestModeBlockMessage(error));
                stopBusyWatch?.();
                stopBusyWatch = null;
                d.destroy();
                return;
              }
              notifyError(error, message, '中断或禁用问题脚本失败');
              await fetchReloadStatus(true);
              if (interruptSent || !reloadBusy.value) {
                stopBusyWatch?.();
                stopBusyWatch = null;
                d.destroy();
              }
            } finally {
              suppressInterruptToast.value = false;
              if (!handoffToAutoReload) {
                disablingAction.value = false;
              }
              dialogBusy.value = false;
            }
          }}
        >
          禁用问题脚本
        </NButton>
      </NFlex>
    ),
  });

  stopBusyWatch = watch(
    () => reloadBusy.value,
    busy => {
      if (!busy && !dialogBusy.value) {
        stopBusyWatch?.();
        stopBusyWatch = null;
        d.destroy();
      }
    }
  );
}

async function executeRecoverSkip(filename: string) {
  try {
    const item = await runJsRecover('skip_script', [filename]);
    if (item.testMode) {
      message.warning('展示模式不支持该操作');
      return;
    }
    if (item.interrupted) {
      message.warning(item.message || '本次恢复重载再次被中断，JS 扩展暂时停止');
      await refreshJsQueries();
      return;
    }
    const skippedCount = item.skippedScripts?.length ?? 0;
    message.success(
      skippedCount > 0 ? `已重新加载，本次临时跳过 ${skippedCount} 个脚本` : '已重新加载'
    );
    needReload.value = false;
    await refreshJsQueries();
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '跳过脚本恢复失败');
    await refreshJsQueries();
  }
}

function handleRecoverSkip(filename: string) {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  const targetScriptName = reloadStatus.value.interruptedScript?.name || '';

  const d = dialog.warning({
    title: '确认跳过该脚本并继续加载',
    content: () => (
      <NFlex vertical size={8}>
        <p style={{ margin: 0, lineHeight: 1.6 }}>
          仅跳过该脚本只对本次恢复生效，不会修改原有启用配置；依赖它的脚本也会在本轮一并跳过。
        </p>
        <p style={{ margin: 0, lineHeight: 1.6 }}>
          <NText type="warning" strong>
            如果你认为这是一次卡死，请直接禁用问题脚本，而不是仅临时跳过加载。
          </NText>
          若未禁用、删除或修复该脚本，下次正常重启时仍会加载它。
        </p>
      </NFlex>
    ),
    action: () => (
      <NFlex justify="end" size="small" wrap>
        <NButton size="small" onClick={() => d.destroy()}>
          取消
        </NButton>
        <NButton
          size="small"
          secondary
          type="primary"
          onClick={() => {
            d.destroy();
            void executeRecoverSkip(filename);
          }}
        >
          仅本次跳过
        </NButton>
        <NButton
          size="small"
          type="warning"
          disabled={!targetScriptName}
          onClick={() => {
            if (!targetScriptName) return;
            d.destroy();
            void handleDisableAndReload(targetScriptName);
          }}
        >
          禁用问题脚本
        </NButton>
      </NFlex>
    ),
  });
}

async function handleDisableAndReload(scriptName: string) {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  if (!scriptName) return;
  disablingAction.value = true;
  try {
    await postSdApiV2JsDisable({
      body: { name: scriptName },
      throwOnError: true,
    });
    if (!disabledSkippedNames.value.includes(scriptName)) {
      disabledSkippedNames.value = [...disabledSkippedNames.value, scriptName];
    }
  } catch (error) {
    disablingAction.value = false;
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '永久禁用脚本失败');
    return;
  }

  try {
    const item = await runJsRecover('reload_all');
    if (item.testMode) {
      message.warning('展示模式不支持该操作');
      return;
    }
    if (item.interrupted) {
      message.warning(
        item.message || `已永久禁用「${scriptName}」，但重新加载再次被中断，JS 扩展暂时停止`
      );
      await refreshJsQueries();
      return;
    }
    message.success(`已永久禁用「${scriptName}」并重新加载其余 JS 扩展`);
    needReload.value = false;
    await refreshJsQueries();
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '重新加载失败');
    await refreshJsQueries();
  } finally {
    disablingAction.value = false;
  }
}

async function handleDisableSkippedScript(scriptName: string) {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  if (!scriptName || disabledSkippedNames.value.includes(scriptName)) return;
  disablingAction.value = true;
  try {
    await postSdApiV2JsDisable({
      body: { name: scriptName },
      throwOnError: true,
    });
    if (!disabledSkippedNames.value.includes(scriptName)) {
      disabledSkippedNames.value = [...disabledSkippedNames.value, scriptName];
    }
    message.success(`已永久禁用「${scriptName}」，下次重启将不再加载`);
    await refreshJsQueries();
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '永久禁用脚本失败');
  } finally {
    disablingAction.value = false;
  }
}

async function handleRecoverAll() {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  try {
    const item = await runJsRecover('reload_all');
    if (item.testMode) {
      message.warning('展示模式不支持该操作');
      return;
    }
    if (item.interrupted) {
      message.warning(item.message || '本次重载已中断，JS 扩展暂时停止');
      await refreshJsQueries();
      return;
    }
    message.success('已重新加载全部 JS 扩展');
    needReload.value = false;
    await refreshJsQueries();
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '重新加载全部失败');
    await refreshJsQueries();
  }
}

async function handleKeepStopped() {
  if (isTestMode.value) {
    message.warning('展示模式不支持该操作');
    return;
  }
  try {
    const item = await runJsRecover('keep_stopped');
    if (item.testMode) {
      message.warning('展示模式不支持该操作');
      return;
    }
    message.info(item.message || 'JS 扩展保持停止状态，原有配置已保留');
  } catch (error) {
    if (isTestModeApiError(error)) {
      message.warning(getTestModeBlockMessage(error));
      return;
    }
    notifyError(error, message, '操作失败');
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
    await Promise.all([statusQuery.refetch(), fetchReloadStatus()]);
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
  pendingDisableReload.value = null;
  if (recordTimer) clearInterval(recordTimer);
});
</script>

<style scoped>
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
