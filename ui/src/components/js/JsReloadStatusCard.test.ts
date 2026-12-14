// @vitest-environment happy-dom
import { describe, expect, it } from 'vitest';
import { mount } from '@vue/test-utils';
import JsReloadStatusCard from './JsReloadStatusCard.vue';
import type { JsReloadStatusView } from '@/features/js/useJsReload';

function baseStatus(overrides: Partial<JsReloadStatusView> = {}): JsReloadStatusView {
  return {
    state: 'idle',
    opId: 'js-reload-1',
    trigger: 'web',
    loopVersion: 1,
    startedAt: 1000,
    finishedAt: 0,
    elapsedMs: 97_000,
    totalScripts: 36,
    loadedScripts: 11,
    currentIndex: 12,
    interruptRequested: false,
    interruptRequestedAt: 0,
    runtimeActive: false,
    keepStopped: false,
    skippedScripts: [],
    message: '',
    ...overrides,
  };
}

describe('JsReloadStatusCard', () => {
  it('加载中展示脚本信息、进度、格式化耗时并触发中断事件', async () => {
    const wrapper = mount(JsReloadStatusCard, {
      props: {
        status: baseStatus({
          state: 'loading',
          currentScript: {
            execId: 'js-reload-1-exec-12',
            name: 'Example Plugin',
            author: 'ExampleAuthor',
            filename: './data/default/scripts/example.js',
            displayFile: 'example.js',
            startedAt: 1000,
            elapsedMs: 97_000,
          },
        }),
        elapsedMs: 97_000,
        isTestMode: false,
        interruptingAction: false,
        recoveringAction: false,
      },
    });

    expect(wrapper.text()).toContain('正在重载 JS 扩展');
    expect(wrapper.text()).toContain('Example Plugin');
    expect(wrapper.text()).toContain('ExampleAuthor');
    expect(wrapper.text()).toContain('example.js');
    expect(wrapper.text()).toContain('12 / 36');
    expect(wrapper.text()).toContain('00:01:37');

    const interruptBtn = wrapper
      .findAll('button')
      .find(btn => btn.text().includes('中断本次重载'));
    expect(interruptBtn).toBeDefined();
    await interruptBtn!.trigger('click');
    expect(wrapper.emitted('interrupt')).toHaveLength(1);
  });

  it('等待原生阻塞返回时提示等待中且不提前报告中断成功', () => {
    const wrapper = mount(JsReloadStatusCard, {
      props: {
        status: baseStatus({
          state: 'interrupting',
          interruptRequested: true,
          currentScript: {
            execId: 'js-reload-1-exec-12',
            name: 'Blocked Plugin',
            author: 'Author',
            filename: './data/default/scripts/blocked.js',
            displayFile: 'blocked.js',
            startedAt: 1000,
            elapsedMs: 5000,
          },
        }),
        elapsedMs: 5000,
        isTestMode: false,
        interruptingAction: false,
        recoveringAction: false,
      },
    });

    expect(wrapper.text()).toContain('已请求中断，正在等待当前操作返回');
    expect(wrapper.text()).not.toContain('本次重载已中断');
  });

  it('中断完成后展示中断位置与四种恢复按钮（含显式禁用并重载）并正确派发事件', async () => {
    const wrapper = mount(JsReloadStatusCard, {
      props: {
        status: baseStatus({
          state: 'interrupted',
          interruptedScript: {
            execId: 'js-reload-1-exec-12',
            name: 'Example Plugin',
            author: 'ExampleAuthor',
            filename: './data/default/scripts/example.js',
            displayFile: 'example.js',
            startedAt: 1000,
            elapsedMs: 97_000,
          },
        }),
        elapsedMs: 97_000,
        isTestMode: false,
        interruptingAction: false,
        recoveringAction: false,
        disablingAction: false,
        disabledScriptNames: [],
      },
    });

    expect(wrapper.text()).toContain('本次重载已中断');
    expect(wrapper.text()).toContain('example.js');
    expect(wrapper.text()).toContain('JS 扩展暂时停止');
    expect(wrapper.text()).toContain('下次正常重启仍会加载它');

    const disableBtn = wrapper
      .findAll('button')
      .find(btn => btn.text().includes('禁用该脚本并重新加载'));
    const skipBtn = wrapper
      .findAll('button')
      .find(btn => btn.text().includes('跳过该脚本重新加载'));
    const allBtn = wrapper.findAll('button').find(btn => btn.text().includes('重新加载全部'));
    const keepBtn = wrapper.findAll('button').find(btn => btn.text().includes('保持停止'));

    expect(disableBtn).toBeDefined();
    await disableBtn!.trigger('click');
    await skipBtn!.trigger('click');
    await allBtn!.trigger('click');
    await keepBtn!.trigger('click');

    expect(wrapper.emitted('disableAndReload')).toEqual([['Example Plugin']]);
    expect(wrapper.emitted('recoverSkip')).toEqual([['./data/default/scripts/example.js']]);
    expect(wrapper.emitted('recoverAll')).toHaveLength(1);
    expect(wrapper.emitted('keepStopped')).toHaveLength(1);
  });

  it('若中断脚本已在确认框中永久禁用，中断卡片展示已永久禁用并隐藏重复禁用与跳过按钮', () => {
    const wrapper = mount(JsReloadStatusCard, {
      props: {
        status: baseStatus({
          state: 'interrupted',
          interruptedScript: {
            execId: 'js-reload-1-exec-12',
            name: 'Example Plugin',
            author: 'ExampleAuthor',
            filename: './data/default/scripts/example.js',
            displayFile: 'example.js',
            startedAt: 1000,
            elapsedMs: 97_000,
          },
        }),
        elapsedMs: 97_000,
        isTestMode: false,
        interruptingAction: false,
        recoveringAction: false,
        disablingAction: false,
        disabledScriptNames: ['Example Plugin'],
      },
    });

    expect(wrapper.text()).toContain('已永久禁用');
    expect(wrapper.text()).toContain('下次正常重启不会再加载它');
    expect(wrapper.findAll('button').some(btn => btn.text().includes('禁用该脚本并重新加载'))).toBe(
      false
    );
    expect(wrapper.findAll('button').some(btn => btn.text().includes('跳过该脚本重新加载'))).toBe(
      false
    );
    expect(wrapper.findAll('button').some(btn => btn.text().includes('重新加载全部'))).toBe(true);
  });

  it('恢复跳过脚本完成后展示重启风险提示、行内永久禁用按钮与已禁用状态', async () => {
    const wrapper = mount(JsReloadStatusCard, {
      props: {
        status: baseStatus({
          state: 'completed',
          runtimeActive: true,
          skippedScripts: [
            {
              name: 'Base',
              author: 'Alice',
              filename: './data/default/scripts/base.js',
              reason: '本次恢复由骰主选择跳过',
            },
            {
              name: 'Child',
              author: 'Bob',
              filename: './data/default/scripts/child.js',
              reason: '依赖的脚本「Alice:Base」本次已跳过',
            },
          ],
        }),
        elapsedMs: 1200,
        isTestMode: false,
        interruptingAction: false,
        recoveringAction: false,
        disablingAction: false,
        disabledScriptNames: ['Child'],
      },
    });

    expect(wrapper.text()).toContain('本次恢复已临时跳过部分脚本');
    expect(wrapper.text()).toContain('下次正常重启时仍会加载它们');
    expect(wrapper.text()).toContain('Base');
    expect(wrapper.text()).toContain('依赖的脚本「Alice:Base」本次已跳过');
    expect(wrapper.text()).toContain('已永久禁用');

    const disableButtons = wrapper
      .findAll('button')
      .filter(btn => btn.text().trim() === '永久禁用');
    expect(disableButtons).toHaveLength(1);
    await disableButtons[0]!.trigger('click');
    expect(wrapper.emitted('disableSkippedScript')).toEqual([['Base']]);
  });
});
