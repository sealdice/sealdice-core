<template>
  <TipBox type="info">
    使用 Yogurt Neo 前，请先在
    <a href="https://sealsignv4.sealdice.com" target="_blank" rel="noopener noreferrer"
      >sealsignv4.sealdice.com</a
    >
    注册账号并获取签名 Token。<template v-if="hasToken"
      >如需更换，请在下方填入新 Token，留空则沿用原值。</template
    >
    <template v-else>请在下方填入签名 Token。</template>
    保存后，海豹会将 Token 写入配置文件 <code>config.json</code>。
  </TipBox>
</template>

<script setup lang="ts">
import TipBox from '@/components/shared/TipBox.vue';

defineProps<{ hasToken?: boolean }>();
</script>

<style scoped>
a {
  color: var(--sd-primary);
  text-decoration: underline;
  overflow-wrap: anywhere;
}
</style>
