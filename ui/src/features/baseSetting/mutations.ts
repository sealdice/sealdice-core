import { useMutation } from '@tanstack/vue-query';
import type { MessageApi } from 'naive-ui';
import type { BaseSettingPatch } from '@/api';
import {
  getSdApiV2BaseLoginSalt,
  postSdApiV2BaseSettingMailTest,
  putSdApiV2BaseSettingValue,
} from '@/api';
import { passwordHash } from '@/features/auth/crypto';
import { notifyError } from '@/features/feedback/notifyError';
import { UploadError } from '@/features/upload/queue';
import { useUploadStore } from '@/features/upload/store';

const uiPasswordMasked = '------';
const mailPasswordMasked = '******';
const tusUIPasswordRequiredCode = 'ERR_UI_PASSWORD_REQUIRED';

export async function saveBaseSettingValue(payload: BaseSettingPatch) {
  const body = { ...payload };
  if (
    typeof body.uiPassword === 'string' &&
    body.uiPassword !== '' &&
    body.uiPassword !== uiPasswordMasked
  ) {
    const salt = await getSdApiV2BaseLoginSalt({ throwOnError: true });
    body.uiPassword = await passwordHash(salt.data.item.salt, body.uiPassword);
  } else {
    delete body.uiPassword;
  }
  if (body.mailPassword === mailPasswordMasked) delete body.mailPassword;

  const { data } = await putSdApiV2BaseSettingValue({
    body,
    throwOnError: true,
  });
  return data.item;
}

export function useBaseSettingMutations(message: MessageApi) {
  const saveMutation = useMutation({
    mutationFn: saveBaseSettingValue,
    onSuccess: () => {
      message.success('保存设置成功');
    },
    onError: error => {
      notifyError(error, message, '保存设置失败');
    },
  });

  const mailTestMutation = useMutation({
    mutationFn: async () => {
      const { data } = await postSdApiV2BaseSettingMailTest({ throwOnError: true });
      return data.item;
    },
    onSuccess: () => {
      message.success('已尝试发送测试邮件');
    },
    onError: error => {
      notifyError(error, message, '发送测试邮件失败');
    },
  });

  const upgradeMutation = useMutation({
    mutationFn: async (file: File) => {
      await useUploadStore().upload(file, 'upgrade');
      return { success: true };
    },
    onSuccess: () => {
      message.info('固件包上传完成，更新时程序可能离线');
    },
    onError: error => {
      if (error instanceof UploadError && error.code === tusUIPasswordRequiredCode) {
        message.warning('请先在“UI 界面密码”中设置访问密码并保存后，再使用固件升级功能');
        return;
      }
      notifyError(error, message, '上传固件包失败');
    },
  });

  return {
    saveMutation,
    mailTestMutation,
    upgradeMutation,
  };
}
