import { computed, onBeforeUnmount, ref, watch, type Ref } from 'vue';
import {
  getSdApiV2JsReloadStatus,
  postSdApiV2JsReload,
  postSdApiV2JsReloadInterrupt,
  postSdApiV2JsReloadRecover,
  type JsReloadResp,
  type JsReloadScriptDto,
  type JsReloadStatusResp,
  type JsSkippedScriptDto,
} from '@/api';

export type JsReloadStateValue =
  | 'idle'
  | 'preparing'
  | 'loading'
  | 'interrupting'
  | 'interrupted'
  | 'completed'
  | 'failed';

export type JsReloadStatusView = {
  state: JsReloadStateValue;
  opId: string;
  trigger: string;
  loopVersion: number;
  startedAt: number;
  finishedAt: number;
  elapsedMs: number;
  totalScripts: number;
  loadedScripts: number;
  currentIndex: number;
  currentScript?: JsReloadScriptDto;
  interruptedScript?: JsReloadScriptDto;
  interruptRequested: boolean;
  interruptRequestedAt: number;
  runtimeActive: boolean;
  keepStopped: boolean;
  skippedScripts: JsSkippedScriptDto[];
  message: string;
  error?: string;
};

export type JsReloadRecoverMode = 'reload_all' | 'skip_script' | 'keep_stopped';

const POLL_INTERVAL_MS = 400;
const TICK_INTERVAL_MS = 250;

function createIdleStatus(): JsReloadStatusView {
  return {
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
    runtimeActive: false,
    keepStopped: false,
    skippedScripts: [],
    message: '',
  };
}

function normalizeReloadState(state: string): JsReloadStateValue {
  switch (state) {
    case 'preparing':
    case 'loading':
    case 'interrupting':
    case 'interrupted':
    case 'completed':
    case 'failed':
      return state;
    default:
      return 'idle';
  }
}

export function normalizeJsReloadStatus(raw?: JsReloadStatusResp | null): JsReloadStatusView {
  if (!raw) return createIdleStatus();
  return {
    state: normalizeReloadState(raw.state),
    opId: raw.opId ?? '',
    trigger: raw.trigger ?? '',
    loopVersion: raw.loopVersion ?? 0,
    startedAt: raw.startedAt ?? 0,
    finishedAt: raw.finishedAt ?? 0,
    elapsedMs: Math.max(0, raw.elapsedMs ?? 0),
    totalScripts: raw.totalScripts ?? 0,
    loadedScripts: raw.loadedScripts ?? 0,
    currentIndex: raw.currentIndex ?? 0,
    currentScript: raw.currentScript,
    interruptedScript: raw.interruptedScript,
    interruptRequested: raw.interruptRequested === true,
    interruptRequestedAt: raw.interruptRequestedAt ?? 0,
    runtimeActive: raw.runtimeActive === true,
    keepStopped: raw.keepStopped === true,
    skippedScripts: Array.isArray(raw.skippedScripts) ? raw.skippedScripts : [],
    message: raw.message ?? '',
    error: raw.error,
  };
}

export function isReloadBusyState(state: JsReloadStateValue): boolean {
  return state === 'preparing' || state === 'loading' || state === 'interrupting';
}

export function useJsReload(options: {
  enabled: Ref<boolean>;
  onSettled?: (status: JsReloadStatusView) => void | Promise<void>;
}) {
  const status = ref<JsReloadStatusView>(createIdleStatus());
  const elapsedMs = ref(0);
  const interruptingAction = ref(false);
  const recoveringAction = ref(false);

  const isBusy = computed(() => isReloadBusyState(status.value.state));
  const isInterrupted = computed(() => status.value.state === 'interrupted');

  let pollTimer: ReturnType<typeof setInterval> | null = null;
  let tickTimer: ReturnType<typeof setInterval> | null = null;
  let pollInFlight = false;
  let requestInFlight = false;
  let anchorElapsedMs = 0;
  let anchorLocalTime = Date.now();
  let wasBusy = false;

  function syncElapsedAnchor(next: JsReloadStatusView) {
    anchorElapsedMs = next.elapsedMs;
    anchorLocalTime = Date.now();
    elapsedMs.value = next.elapsedMs;
  }

  function ensureTicker() {
    if (tickTimer !== null) return;
    tickTimer = setInterval(() => {
      if (!isBusy.value) {
        stopTicker();
        return;
      }
      elapsedMs.value = anchorElapsedMs + Math.max(0, Date.now() - anchorLocalTime);
    }, TICK_INTERVAL_MS);
  }

  function stopTicker() {
    if (tickTimer !== null) {
      clearInterval(tickTimer);
      tickTimer = null;
    }
  }

  function startPolling() {
    if (pollTimer !== null) return;
    pollTimer = setInterval(() => {
      void fetchStatus();
    }, POLL_INTERVAL_MS);
  }

  function stopPolling() {
    if (pollTimer !== null) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  function applyStatus(next: JsReloadStatusView) {
    const prevBusy = wasBusy;
    const nextBusy = isReloadBusyState(next.state);
    status.value = next;
    wasBusy = nextBusy;
    syncElapsedAnchor(next);

    if (nextBusy) {
      ensureTicker();
      startPolling();
    } else {
      stopTicker();
      if (!requestInFlight) {
        stopPolling();
      }
      if (prevBusy && options.onSettled) {
        void options.onSettled(next);
      }
    }
  }

  async function fetchStatus(): Promise<JsReloadStatusView> {
    if (!options.enabled.value || pollInFlight) return status.value;
    pollInFlight = true;
    try {
      const { data } = await getSdApiV2JsReloadStatus({ throwOnError: true });
      const normalized = normalizeJsReloadStatus(data.item);
      applyStatus(normalized);
      return normalized;
    } catch {
      return status.value;
    } finally {
      pollInFlight = false;
    }
  }

  async function reload(): Promise<JsReloadResp> {
    requestInFlight = true;
    startPolling();
    void fetchStatus();
    try {
      const { data } = await postSdApiV2JsReload({ throwOnError: true });
      return data.item;
    } finally {
      requestInFlight = false;
      await fetchStatus();
    }
  }

  async function interrupt() {
    const cur = status.value;
    if (!cur.opId) {
      throw new Error('当前没有可中断的重载操作');
    }
    interruptingAction.value = true;
    try {
      const { data } = await postSdApiV2JsReloadInterrupt({
        body: {
          opId: cur.opId,
          execId: cur.currentScript?.execId || undefined,
          loopVersion: cur.loopVersion || undefined,
        },
        throwOnError: true,
      });
      if (data.item.status) {
        applyStatus(normalizeJsReloadStatus(data.item.status));
      }
      startPolling();
      return data.item;
    } finally {
      interruptingAction.value = false;
    }
  }

  async function recover(mode: JsReloadRecoverMode, skipScripts?: string[]): Promise<JsReloadResp> {
    recoveringAction.value = true;
    const runsReload = mode === 'reload_all' || mode === 'skip_script';
    if (runsReload) {
      requestInFlight = true;
      startPolling();
      void fetchStatus();
    }
    try {
      const { data } = await postSdApiV2JsReloadRecover({
        body: {
          mode,
          skipScripts: skipScripts?.length ? skipScripts : undefined,
        },
        throwOnError: true,
      });
      return data.item;
    } finally {
      recoveringAction.value = false;
      if (runsReload) {
        requestInFlight = false;
      }
      await fetchStatus();
    }
  }

  watch(
    () => options.enabled.value,
    enabled => {
      if (enabled) {
        void fetchStatus();
      } else {
        stopPolling();
        stopTicker();
      }
    },
    { immediate: true }
  );

  onBeforeUnmount(() => {
    stopPolling();
    stopTicker();
  });

  return {
    status,
    elapsedMs,
    isBusy,
    isInterrupted,
    interruptingAction,
    recoveringAction,
    fetchStatus,
    reload,
    interrupt,
    recover,
  };
}
