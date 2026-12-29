import type { FormConfigItem } from '@/api';
import { type DynamicFormModel, fieldKeyOf } from '@/components/shared/dynamicFormModel';
import { buildOfficialQQCreateConfig, type OfficialQQMode } from './officialQQ';

type ConnectionFormOptions = {
  protocolKey?: string;
  schema: FormConfigItem[];
  model: DynamicFormModel;
  savedConfig?: DynamicFormModel;
  officialQQMode?: OfficialQQMode;
};

// 创建和编辑共用同一套字段显示和提交规则，不修改原始表单或查询缓存。
export function buildConnectionForm({
                                      protocolKey,
                                      schema,
                                      model,
                                      savedConfig,
                                      officialQQMode,
                                    }: ConnectionFormOptions) {
  if (protocolKey === 'officialqq') {
    schema = schema.filter(item => {
      const key = fieldKeyOf(item);
      if (!model.useWebhook && (key === 'webhookPath' || key === 'webhookPort')) return false;
      return officialQQMode !== 'qrcode' || (key !== 'appID' && key !== 'appSecret');
    });
    const config = officialQQMode
      ? buildOfficialQQCreateConfig(model, officialQQMode)
      : { ...model };
    return { schema, config, isYogurtNeo: false };
  }

  const config = { ...model };
  const isYogurtNeo = protocolKey === 'milky-internal' && model.builtInMode === 'yogurtNeo';
  if (protocolKey === 'milky-internal') {
    const token = String(model.signToken ?? '').trim();
    if (isYogurtNeo && token) config.signToken = token;
    else delete config.signToken;

    if (!isYogurtNeo) {
      schema = schema.filter(item => fieldKeyOf(item) !== 'signToken');
    } else if (savedConfig?.builtInMode !== 'yogurtNeo') {
      schema = schema.map(item =>
        fieldKeyOf(item) === 'signToken'
          ? { ...item, is_required: 1, placeholder: '请填写 SealSign 颁发的签名 Token' }
          : item
      );
    }
  }
  return { schema, config, isYogurtNeo };
}
