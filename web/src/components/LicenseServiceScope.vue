<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { X } from 'lucide-vue-next';
import { api } from '../api/client';
import type { LicenseServiceScopeData, ServiceScopeSelection } from '../api/types';
import { errorMessage, notifySuccess } from '../composables/useToast';

const props = defineProps<{ licenseId: number }>();
const emit = defineEmits<{ close: [] }>();
const dialog = ref<HTMLDialogElement>();
const scope = ref<LicenseServiceScopeData>();
const mode = ref<ServiceScopeSelection['mode']>('none');
const selected = ref<string[]>([]);
const busy = ref(false);
const error = ref('');
const labels = { all: '允许全部', allowlist: '指定服务', none: '全部禁止' } as const;
const allowedCount = computed(() => scope.value?.services.filter(item => item.allowed).length ?? 0);
const unavailable = computed(() => scope.value?.service_identifiers.filter(
  id => !scope.value?.services.some(item => item.identifier === id && item.status === 1),
) ?? []);

function display(data: LicenseServiceScopeData) {
  scope.value = data;
  mode.value = data.mode;
  selected.value = data.service_identifiers.filter(id => !unavailable.value.includes(id));
}

async function load() {
  busy.value = true;
  error.value = '';
  try {
    display(await api.getLicenseServiceScope(props.licenseId));
  } catch (err) {
    error.value = errorMessage(err);
  } finally {
    busy.value = false;
  }
}

async function save() {
  if (busy.value || !scope.value) return;
  busy.value = true;
  error.value = '';
  try {
    display(await api.replaceLicenseServiceScope(props.licenseId, {
      mode: mode.value === 'allowlist' && !selected.value.length ? 'none' : mode.value,
      service_identifiers: mode.value === 'allowlist' ? selected.value : [],
    }));
    notifySuccess('远控范围已保存');
  } catch (err) {
    error.value = errorMessage(err);
  } finally {
    busy.value = false;
  }
}

onMounted(() => {
  dialog.value?.showModal();
  void load();
});
</script>

<template>
  <dialog ref="dialog" class="modal-panel" aria-labelledby="scope-title" @cancel.prevent="!busy && emit('close')">
    <form class="form-panel" @submit.prevent="save">
      <div class="modal-head">
        <h2 id="scope-title">License #{{ licenseId }} 的远控范围</h2>
        <button class="icon-button" type="button" aria-label="关闭" :disabled="busy" @click="emit('close')">
          <X :size="16" />
        </button>
      </div>
      <p v-if="error" class="alert bad" role="alert">{{ error }}</p>
      <template v-if="scope">
        <p role="status">
          产品 #{{ scope.product_id }} · 当前{{ labels[scope.mode] }} · 允许 {{ allowedCount }} 项
          <span v-if="scope.legacy">（沿用历史规则）</span>
        </p>
        <p>只影响远控服务，仍须具备有效绑定和授权。客户端功能掩码独立生效。</p>
        <label>范围模式
          <select v-model="mode" :disabled="busy">
            <option v-for="(label, value) in labels" :key="value" :value="value">{{ label }}</option>
          </select>
        </label>
        <p v-if="mode === 'all'">包括未来新增的通用服务和该产品的专属服务。</p>
        <p v-else-if="mode === 'none' || !selected.length" class="alert bad">保存后将禁止所有远控服务。</p>
        <p v-if="unavailable.length" class="alert bad">以下服务已不可用，保存时将移出名单。{{ unavailable.join('、') }}</p>
        <div v-if="scope.services.length" class="scope-list">
          <label v-for="item in scope.services" :key="item.identifier" class="scope-item">
            <input
              v-if="mode === 'allowlist'" v-model="selected" type="checkbox"
              :value="item.identifier" :disabled="busy || item.status !== 1"
            />
            <span>
              <strong>{{ item.name }}</strong>
              <small>{{ item.identifier }} · {{ item.product_id ? '产品专属' : '通用' }}</small>
            </span>
            <span :class="{ allowed: item.allowed }">{{ item.status !== 1 ? '已停用' : item.allowed ? '当前允许' : '当前禁止' }}</span>
          </label>
        </div>
        <p v-else>暂无适用于该产品的控制服务。</p>
        <div class="button-row">
          <button class="primary-button" type="submit" :disabled="busy">保存范围</button>
          <button class="secondary-button" type="button" :disabled="busy" @click="emit('close')">关闭窗口</button>
        </div>
      </template>
      <p v-else-if="busy">正在加载远控范围…</p>
      <button v-else class="secondary-button" type="button" @click="load">重新加载</button>
    </form>
  </dialog>
</template>

<style scoped>
dialog { width: min(570px, calc(100vw - 36px)); color: inherit; }
dialog::backdrop { background: rgba(14, 24, 28, 0.42); }
p { margin: 0; font-size: 13px; line-height: 1.6; overflow-wrap: anywhere; }
.scope-list { max-height: 34vh; overflow-y: auto; }
.scope-item { display: flex; align-items: center; gap: 12px; border-bottom: 1px solid #e1e9e6; padding: 10px 2px; }
.scope-item input { width: 16px; height: 16px; flex-shrink: 0; accent-color: #14765f; }
.scope-item span:first-of-type { flex: 1; min-width: 0; overflow-wrap: anywhere; }
.scope-item small { display: block; padding-top: 4px; }
.allowed { color: #14765f; font-weight: 600; }
</style>
