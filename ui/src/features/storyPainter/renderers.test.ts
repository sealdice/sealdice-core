import { defaultStoryPainterOptions, type StoryPainterLogItem } from './types';
import {
  normalizeStoryPainterPlainMessage,
  renderForumText,
  renderPreviewHtml,
  renderTrgText,
} from './renderers';
import { expect, it } from 'vitest';

it('论坛代码保留换行与纯文本，回声工坊输出掷骰指令', () => {
  const options = defaultStoryPainterOptions();
  options.timeHide = true;

  const chars = [{ name: 'Alice', IMUserId: '1001', role: '角色' as const, color: '#db2777' }];

  const item: StoryPainterLogItem = {
    id: 1,
    nickname: 'Alice',
    IMUserId: '1001',
    time: 10,
    message: 'first\nsecond <tag>',
    isDice: false,
    commandId: 0,
  };

  const forum = renderForumText(
    item,
    chars,
    options,
    {
      bbsUseSpaceWithMultiLine: true,
      bbsUseColorName: false,
    },
    '#db2777'
  );

  expect(forum).toContain('\n\u2002<Alice>second <tag>');
  expect(forum).not.toContain('<span');
  expect(forum).not.toContain('<br');
  expect(forum).not.toContain('&lt;tag&gt;');

  const trg = renderTrgText(
    {
      ...item,
      message: 'roll',
      isDice: true,
      commandInfo: {
        cmd: 'roll',
        pcName: 'Alice',
        items: [{ expr: 'D100', result: 30 }],
      },
    },
    chars,
    options,
    true
  );

  expect(trg).toContain('# [Alice]:roll');
  expect(trg).toContain('\n<dice>:(Alice的D100,100,NA,30)');
});

it('表情图片过滤仅移除完整的官方 QQ 表情标签，保留相邻的台词', () => {
  const options = defaultStoryPainterOptions();
  const face = '<faceType=6,faceId="0",ext="eyJ0ZXh0IjoiIn0=">';
  const largeFace = '<faceType=4,faceId="",ext="+/8=">';
  const item: StoryPainterLogItem = {
    id: 1,
    nickname: 'Alice',
    IMUserId: '1001',
    time: 10,
    message: '打开' + face + largeFace + '<门>，进入。',
    isDice: false,
    commandId: 0,
  };

  expect(normalizeStoryPainterPlainMessage(item, [], options)).toBe(item.message);

  options.imageHide = true;
  const preview = renderPreviewHtml(item, [], options, '#db2777');
  expect(preview).not.toContain('faceType=');
  expect(preview).toContain('打开&lt;门&gt;，进入。');
  expect(normalizeStoryPainterPlainMessage(item, [], options)).toBe('打开<门>，进入。');

  const partial = '<faceType=6,未完的台词>';
  expect(normalizeStoryPainterPlainMessage({ ...item, message: partial + face }, [], options)).toBe(
    partial
  );
});
