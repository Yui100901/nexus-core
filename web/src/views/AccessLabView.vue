<script setup lang="ts">
import { reactive, ref, watch } from 'vue';
import { HeartPulse, PlugZap } from 'lucide-vue-next';
import { api, adminReady } from '../api/client';
import { errorMessage, notifyError, notifySuccess } from '../composables/useToast';

const form = reactive({
  device_code: 'demo-node-001',
  license_key: '',
  product_id: 1,
  version_code: '1.0.0',
});

const pending = ref(false);
const nodeToken = ref('');
const registeredNode = ref<number>();
const features = ref<string>();
watch(form, () => {
  registeredNode.value = undefined;
  features.value = undefined;
  nodeToken.value = '';
}, { flush: 'sync' });

async function run(register: boolean) {
  if (pending.value || !form.license_key) return;
  pending.value = true;
  const input = { ...form };
  form.license_key = '';
  try {
    if (adminReady.value) {
      const security = await api.productSecurity(input.product_id);
      if (security.enabled) {
        notifyError('该产品已启用设备认证，请使用安全接入示例。未发送 License Key。');
        return;
      }
    }
    if (register) {
      const result = await api.registerAccess(input);
      features.value = result.feature_mask;
      registeredNode.value = result.node_id;
      nodeToken.value = result.node_token || '';
      notifySuccess('注册成功');
    } else {
      features.value = (await api.heartbeat(input)).feature_mask;
      notifySuccess('心跳成功');
    }
  } catch (err) {
    notifyError(errorMessage(err));
  } finally {
    pending.value = false;
  }
}

async function copyNodeToken() {
  try {
    await navigator.clipboard.writeText(nodeToken.value);
    notifySuccess('节点令牌已复制，请妥善保管');
  } catch {
    notifyError('复制失败，请检查剪贴板权限并使用 HTTPS 或本机地址');
  }
}
</script>

<template>
  <section class="page">
    <div class="page-head">
      <div>
        <h1>接入调试</h1>
        <p>此处仅模拟兼容模式的注册和心跳。已启用设备认证的产品请使用安全接入示例。</p>
        <p v-if="!adminReady" class="alert bad" role="alert">未登录时无法预查产品接入模式。仅在确认兼容模式后输入测试 Key，提交时将向所选 API 发送完整 Key。</p>
      </div>
    </div>

    <form class="panel form-panel wide-form" @submit.prevent="run(true)">
      <h2>客户端参数</h2>
      <div class="grid two compact">
        <label>设备码<input v-model="form.device_code" :disabled="pending" required /></label>
        <label>License Key<input v-model="form.license_key" :disabled="pending" type="password" autocomplete="off" required /></label>
        <label>产品 ID<input v-model.number="form.product_id" type="number" min="1" :disabled="pending" required /></label>
        <label>版本号<input v-model="form.version_code" :disabled="pending" required /></label>
      </div>
      <div class="button-row">
        <button class="primary-button" type="submit" :disabled="pending || !form.license_key"><PlugZap :size="16" /> 注册</button>
        <button class="secondary-button" type="button" :disabled="pending || !form.license_key" @click="run(false)"><HeartPulse :size="16" /> 心跳</button>
      </div>
      <p v-if="features !== undefined" class="feature-mask">当前功能掩码 {{ features || '无' }}</p>
      <div v-if="registeredNode" class="button-row wrap">
        <span>节点 #{{ registeredNode }} 已注册</span>
        <button v-if="nodeToken" class="secondary-button" type="button" @click="copyNodeToken">复制节点令牌</button>
        <button v-if="nodeToken" class="secondary-button" type="button" @click="nodeToken = ''">清除令牌</button>
      </div>
    </form>
  </section>
</template>

<style scoped>
.feature-mask {
  overflow-wrap: anywhere;
}
</style>
