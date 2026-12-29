import type { EndPointInfo, WorkflowResp } from '@/api';
import { expect, it } from 'vitest';
import {
  getEndpointDetailRows,
  getEndpointMetricRows,
  getEndpointTargetLabel,
  getWorkflowTag,
  getWorkflowText,
} from './endpointDisplay';

const endpoint: EndPointInfo = {
  adapter: {
    connectUrl: 'ws://127.0.0.1:3000',
    signServerVer: '30366',
    signServerName: 'sealdice',
  },
  cmdExecutedLastTime: 0,
  cmdExecutedNum: 3,
  enable: true,
  groupNum: 2,
  id: 'ep-1',
  isPublic: false,
  nickname: '',
  onlineTotalTime: 0,
  platform: 'QQ',
  protocolType: 'onebot',
  relWorkDir: '',
  state: 1,
  userId: 'QQ:10001',
};

it('maps workflow states to tags and detailed text', () => {
  const workflow: WorkflowResp = {
    state: 'failed',
    failedReason: 'invalid token',
    hasQRCode: false,
    loginState: 0,
  };
  const tag = getWorkflowTag(workflow);
  if (tag?.text !== '登录失败' || tag.type !== 'error')
    throw new Error(`unexpected tag = ${JSON.stringify(tag)}`);
  if (getWorkflowText(workflow) !== '登录失败：invalid token') {
    throw new Error(`unexpected workflow text = ${getWorkflowText(workflow)}`);
  }
});

it('builds endpoint detail rows without platform logic in the page', () => {
  const rows = getEndpointDetailRows(endpoint, { state: 'qrcode', hasQRCode: true, loginState: 0 });
  const rowMap = new Map(rows);
  if (rowMap.get('账号') !== 'QQ:10001')
    throw new Error(`unexpected account = ${rowMap.get('账号')}`);
  if (rowMap.has('群组数量')) throw new Error('account metrics should not repeat in card details');
  if (rowMap.get('连接地址') !== 'ws://127.0.0.1:3000') {
    throw new Error(`unexpected connect url = ${rowMap.get('连接地址')}`);
  }
  if (rowMap.get('签名服务') !== 'sealdice')
    throw new Error(`unexpected sign server = ${rowMap.get('签名服务')}`);
});

it('账号卡片区分两个内置 Yogurt 协议端', () => {
  const mode = (built_in_mode: string) =>
    new Map(
      getEndpointDetailRows(
        { ...endpoint, protocolType: 'milky', adapter: { built_in_mode } },
        null
      )
    ).get('协议端');
  expect(mode('yogurt')).toBe('Yogurt');
  expect(mode('yogurtNeo')).toBe('Yogurt Neo');
});

it('builds the stable account metrics used by connection cards', () => {
  const metrics = getEndpointMetricRows(endpoint);
  if (
    JSON.stringify(metrics) !==
    JSON.stringify([
      ['群组数量', '2'],
      ['累计响应指令', '3'],
      ['上次执行指令', '尚无记录'],
    ])
  ) {
    throw new Error(`unexpected metrics = ${JSON.stringify(metrics)}`);
  }
});

if (getEndpointTargetLabel(endpoint) !== 'QQ:10001（QQ，ID: ep-1）') {
  throw new Error(`unexpected endpoint target = ${getEndpointTargetLabel(endpoint)}`);
}
