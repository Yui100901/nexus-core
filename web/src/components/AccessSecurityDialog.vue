<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { Copy, ShieldCheck, X } from 'lucide-vue-next';
import { api } from '../api/client';
import type { AccessSecurity, DeviceGrant } from '../api/types';
import { formatDate } from '../utils/status';
import StatusBadge from './StatusBadge.vue';

const props = defineProps<{ productId: number; productName?: string; licenseId?: number }>();
const emit = defineEmits<{ close: [] }>();
const dialog = ref<HTMLDialogElement>();
const security = ref<AccessSecurity>();
const device = ref('');
const grant = ref<DeviceGrant>();
const confirming = ref(false);
const waiting = ref(false);
const error = ref('');
const notice = ref('');
const profile = computed(() => security.value?.enabled ? JSON.stringify(security.value.profile, null, 2) : '');
const action = computed(() => security.value?.enabled ? 'rotate' : 'enable');
const label = computed(() => props.licenseId ? '签发恢复码' : action.value === 'enable' ? '启用设备认证' : '轮换应用密钥');
let closed = false;
let expiryTimer: number | undefined;

function clear() {
  closed = true;
  window.clearTimeout(expiryTimer);
  grant.value = undefined;
  device.value = '';
  security.value = undefined;
}

function close() {
  clear();
  emit('close');
}

async function load() {
  if (waiting.value) return;
  waiting.value = true;
  error.value = '';
  try {
    const state = await api.productSecurity(props.productId);
    if (!closed) security.value = state;
  } catch {
    error.value = '无法读取该产品的接入配置，请检查服务版本与管理权限。';
  } finally {
    waiting.value = false;
  }
}

function confirm(value: boolean) {
  confirming.value = value;
  notice.value = error.value = '';
}

async function submit() {
  if (waiting.value || !confirming.value || !security.value || closed) return;
  waiting.value = true;
  try {
    if (props.licenseId) {
      if (!security.value.enabled || !device.value.trim()) return;
      const result = await api.issueDeviceGrant(props.licenseId, device.value);
      if (closed) return;
      const delay = Date.parse(result.expires_at) - Date.now();
      if (typeof result.grant !== 'string' || !result.grant || !Number.isFinite(delay) || delay <= 0) {
        throw new Error('无效的恢复码响应');
      }
      grant.value = result;
      expiryTimer = window.setTimeout(close, Math.min(delay, 600_000));
    } else {
      const updated = await api.productSecurity(props.productId, action.value);
      if (closed) return;
      security.value = updated;
      notice.value = '请把下方最新配置分发到该产品的客户端，并重新激活。';
    }
  } catch {
    // Never render a credential echoed by an intermediary or retry a write automatically.
    if (props.licenseId) {
      error.value = '未收到有效恢复码。请先核对设备码、绑定和审计记录，重新签发将使先前的恢复码失效。';
    } else {
      security.value = undefined;
      error.value = '未确认更新结果，请重新加载并核对接入配置。';
    }
  } finally {
    waiting.value = confirming.value = false;
  }
}

async function copy(value: string) {
  error.value = notice.value = '';
  try {
    await navigator.clipboard.writeText(value);
    notice.value = grant.value ? '已复制恢复码，交付后请清理剪贴板历史。' : '已复制客户端配置。';
  } catch {
    error.value = '无法访问剪贴板，请选中文本手动复制。';
  }
}

onMounted(() => {
  window.addEventListener('pagehide', close);
  dialog.value?.showModal();
  void load();
});
onUnmounted(() => {
  window.removeEventListener('pagehide', close);
  clear();
});
</script>

<template>
  <dialog ref="dialog" class="modal-panel" aria-labelledby="security-title" @cancel.prevent="!waiting && close()">
    <div class="form-panel">
      <div class="modal-head">
        <h2 id="security-title">{{ licenseId ? '设备恢复码' : '接入密钥' }} · {{ licenseId ? 'License #' + licenseId : productName }}</h2>
        <button class="icon-button" type="button" aria-label="关闭" :disabled="waiting" @click="close"><X :size="16" /></button>
      </div>
      <div class="button-row">
        <strong>产品 #{{ productId }}</strong>
        <StatusBadge v-if="security" :label="security.enabled ? '已启用设备认证' : '兼容模式'" :tone="security.enabled ? 'good' : 'idle'" />
      </div>
      <p v-if="error" class="alert bad" role="alert">{{ error }}</p>
      <p v-if="notice" class="notice" role="status">{{ notice }}</p>
      <template v-if="!security">
        <p v-if="waiting">正在读取接入配置…</p>
        <button v-else class="secondary-button" type="button" @click="load">重新加载</button>
      </template>
      <template v-else-if="confirming">
        <p v-if="licenseId" class="alert bad">
          签发后，设备「{{ device }}」在此 License 下的旧证书和会话立即失效，在线席位同时释放。请核实申请人身份。
        </p>
        <p v-else class="alert bad">
          {{ security.enabled ? '轮换后，旧配置及设备证书立即失效。' : '启用后无法恢复兼容模式，旧版客户端将无法接入。' }}
          该产品的所有在线席位将立即释放，旧会话失效。请分发新配置并安排重新激活。
        </p>
        <div class="button-row wrap">
          <button class="secondary-button" type="button" :disabled="waiting" @click="confirm(false)">取消</button>
          <button class="danger-button" type="button" :disabled="waiting" @click="submit">{{ waiting ? '正在提交…' : '确认' + label }}</button>
        </div>
      </template>
      <template v-else-if="licenseId">
        <p v-if="!security.enabled">该产品仍使用兼容模式，无需设备恢复码。可在产品管理中查看接入密钥。</p>
        <template v-else-if="grant">
          <p>设备「{{ device }}」· 仅可使用一次，有效至 {{ formatDate(grant.expires_at) }}。关闭后无法再次查看。</p>
          <label>一次性恢复码<input :value="grant.grant" readonly autocomplete="off" spellcheck="false" /></label>
          <p>请通过安全渠道交付。设备需同时提交原 License Key 并用设备私钥签名。</p>
          <div class="button-row wrap">
            <button class="primary-button" type="button" @click="copy(grant.grant)"><Copy :size="15" /> 复制恢复码</button>
            <button class="secondary-button" type="button" @click="close">已交付，关闭</button>
          </div>
        </template>
        <template v-else>
          <p>适用于设备密钥丢失或强制下线后的重新授权。恢复码有效期 10 分钟。普通续费无需签发。</p>
          <label>设备码<input v-model="device" autocomplete="off" spellcheck="false" placeholder="输入已绑定设备的完整设备码" /></label>
          <p>同一绑定恢复不增加设备名额。换机后设备码改变时，请先解绑旧设备。</p>
          <div class="button-row">
            <button class="primary-button" type="button" :disabled="!device.trim()" @click="confirm(true)">签发恢复码</button>
          </div>
        </template>
      </template>
      <template v-else>
        <template v-if="security.enabled">
          <p>App Key <code>{{ security.profile.app_key }}</code></p>
          <label>客户端配置 JSON<textarea :value="profile" rows="8" readonly spellcheck="false"></textarea></label>
          <p>仅含应用标识和服务端公钥。请通过可信渠道分发，客户端还需独立生成设备私钥。</p>
        </template>
        <p v-else>为该产品生成独立的 App Key 和服务端密钥。启用后，设备注册、激活与心跳均需使用加密签名协议。</p>
        <div class="button-row wrap">
          <button v-if="security.enabled" class="primary-button" type="button" @click="copy(profile)"><Copy :size="15" /> 复制接入配置</button>
          <button :class="security.enabled ? 'danger-button' : 'primary-button'" type="button" @click="confirm(true)">
            <ShieldCheck :size="15" /> {{ label }}
          </button>
        </div>
      </template>
    </div>
  </dialog>
</template>

<style scoped>
dialog { width: min(570px, calc(100vw - 36px)); color: inherit; }
dialog::backdrop { background: rgba(14, 24, 28, 0.42); }
p { margin: 0; font-size: 13px; line-height: 1.6; }
.notice { color: #14765f; }
p, h2, textarea { overflow-wrap: anywhere; }
label, textarea, input { min-width: 0; }
textarea, code { font-family: monospace; color: #1e4e46; }
</style>
