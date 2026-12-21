<script setup lang="ts">
import { onMounted, onUnmounted, reactive, ref } from 'vue';
import { Copy, Edit3, KeyRound, Plus, RefreshCw, Save, Trash2, X } from 'lucide-vue-next';
import { api, controlEnabled, isManager, canOperate } from '../api/client';
import AccessSecurityDialog from '../components/AccessSecurityDialog.vue';
import LicenseServiceScope from '../components/LicenseServiceScope.vue';
import type { IssuedLicenseData, LicenseData, LicensePatch } from '../api/types';
import ConfirmDialog from '../components/ConfirmDialog.vue';
import LicenseArchive from '../components/LicenseArchive.vue';
import StatusBadge from '../components/StatusBadge.vue';
import { errorMessage, notifyError, notifySuccess } from '../composables/useToast';
import { formatDate, licenseStatusLabel, statusTone } from '../utils/status';

const loading = ref(false);
const error = ref('');
const licenses = ref<LicenseData[]>([]);
const selected = ref<LicenseData | null>(null);
const recoveryLicense = ref<LicenseData | null>(null);
const scopeLicenseId = ref<number | null>(null);
const showCreate = ref(false);
const issuing = ref(false);
const issued = ref<Array<Pick<IssuedLicenseData, 'id' | 'license_key' | 'feature_mask'>>>([]);
const licenseDialogOpen = ref(false);

const filters = reactive({
  product_id: undefined as number | undefined,
  status: undefined as number | undefined,
  license_key_suffix: '',
  page: 1,
  page_size: 20,
});
const createForm = reactive({ product_id: 1, validity_hours: 720, max_nodes: 2, max_concurrent: 1, feature_mask: '', remark: '' });
const batchForm = reactive({ product_id: 1, validity_hours: 720, max_nodes: 2, max_concurrent: 1, count: 10, feature_mask: '', remark: '' });
const editForm = reactive({ id: 0, max_nodes: 0, max_concurrent: 0, feature_mask: '', remark: '' });
const renewForm = reactive({ id: 0, extra_hours: '' as number | '' });
const renewing = ref(false);
const confirmDialog = reactive({
  open: false,
  title: '',
  message: '',
  confirmLabel: '确认执行',
  action: null as null | (() => Promise<unknown>),
});

async function run(action: () => Promise<unknown>, refresh = false) {
  error.value = '';
  try {
    await action();
    if (refresh) await loadLicenses();
    notifySuccess();
    return true;
  } catch (err) {
    notifyError(errorMessage(err));
    return false;
  }
}

function askConfirm(title: string, message: string, confirmLabel: string, action: () => Promise<unknown>) {
  confirmDialog.title = title;
  confirmDialog.message = message;
  confirmDialog.confirmLabel = confirmLabel;
  confirmDialog.action = action;
  confirmDialog.open = true;
}

function closeConfirm() {
  confirmDialog.open = false;
  confirmDialog.action = null;
}

async function confirmDangerAction() {
  const action = confirmDialog.action;
  closeConfirm();
  if (action) await run(action, true);
}

async function loadLicenses() {
  loading.value = true;
  error.value = '';
  try {
    licenses.value = await api.listLicenses(filters);
  } catch (err) {
    error.value = err instanceof Error ? err.message : '加载失败';
  } finally {
    loading.value = false;
  }
}

function openLicenseDialog(license: LicenseData) {
  selected.value = license;
  editForm.id = license.id;
  editForm.max_nodes = license.max_nodes ?? 0;
  editForm.max_concurrent = license.max_concurrent ?? 0;
  editForm.feature_mask = license.feature_mask || '';
  editForm.remark = license.remark || '';
  renewForm.id = license.id;
  renewForm.extra_hours = '';
  licenseDialogOpen.value = true;
}

function closeLicenseDialog() {
  licenseDialogOpen.value = false;
}

async function copyKey(key: string) {
  try {
    await navigator.clipboard.writeText(key);
    notifySuccess('License Key 已复制');
  } catch {
    notifyError('无法访问剪贴板，请选中并手动复制');
  }
}

function copyAllIssued() {
  return copyKey(issued.value.map(({ id, license_key }) => `${id}\t${license_key}`).join('\n'));
}

function clearIssued() {
  issued.value = [];
}

function validFeatures(mask: string) {
  if ([...mask].length > 255 || mask.trim() !== mask || /[\p{Cc}\uFFFD]/u.test(mask)) {
    notifyError('功能掩码最多 255 个字符，不能包含首尾空白、控制字符或替换字符');
    return false;
  }
  return true;
}

async function createLicense(batch = false) {
  const form = batch ? batchForm : createForm;
  if (issuing.value || issued.value.length || !validFeatures(form.feature_mask)) return;
  issuing.value = true;
  try {
    const results = batch
      ? await api.batchCreateLicenses({ ...batchForm, remark: batchForm.remark || null })
      : [await api.createLicense({ ...createForm, remark: createForm.remark || null })];
    issued.value = results.map(({ id, license_key, feature_mask }) => ({ id, license_key, feature_mask }));
    form.feature_mask = '';
    showCreate.value = false;
    await loadLicenses();
  } catch (err) {
    notifyError(errorMessage(err));
  } finally {
    issuing.value = false;
  }
}

async function saveLicense() {
  const original = selected.value;
  if (!original) return;
  const changes: LicensePatch = {};
  if (editForm.max_nodes !== original.max_nodes) changes.max_nodes = editForm.max_nodes;
  if (editForm.max_concurrent !== original.max_concurrent) changes.max_concurrent = editForm.max_concurrent;
  if (editForm.feature_mask !== (original.feature_mask ?? '')) {
    if (!validFeatures(editForm.feature_mask)) return;
    changes.feature_mask = editForm.feature_mask;
  }
  if (editForm.remark !== (original.remark ?? '')) changes.remark = editForm.remark || null;
  if (!Object.keys(changes).length) {
    closeLicenseDialog();
    return;
  }
  const ok = await run(() => api.updateLicense(original.id, changes), true);
  if (ok) closeLicenseDialog();
}

function shorteningMessage(id: number, hours: number) {
  const message = `确认将 License #${id} 的有效期缩短 ${-hours} 小时？`;
  // The editor may have stayed open through a prior renewal. Use the refreshed row.
  const current = !error.value && licenses.value.find(row => row.id === id);
  if (!current) return message;
  if (current.status === 0) {
    return message + `首次激活时可用时长预计为 ${Math.max(0, current.validity_hours + hours)} 小时。`;
  }
  if (current.status !== 1 || !current.expired_at) return message;
  const now = Date.now();
  const before = Date.parse(current.expired_at);
  const after = new Date(before + hours * 3_600_000);
  if (before <= now || Number.isNaN(after.getTime())) return message;
  const warning = after.getTime() <= now ? '确认后将立即过期并释放在线席位。' : '';
  return message + `到期时间预计从 ${formatDate(current.expired_at)} 变为 ${after.toLocaleString()}。${warning}`;
}

function requestRenewal() {
  const { id, extra_hours: hours } = renewForm;
  if (renewing.value || loading.value || confirmDialog.open) return;
  if (!hours || !Number.isSafeInteger(hours)) {
    notifyError('请填写非零整数小时数');
    return;
  }
  const submit = async () => {
    renewing.value = true;
    try {
      await api.renewLicense(id, hours);
      // Require fresh input even if the response arrives between two clicks.
      if (renewForm.id === id) renewForm.extra_hours = '';
    } finally {
      renewing.value = false;
    }
  };
  if (hours < 0) {
    askConfirm('缩短授权有效期', shorteningMessage(id, hours), '确认缩期', submit);
    return;
  }
  void run(submit, true);
}

function confirmForceOffline(license: LicenseData) {
  const id = license.id;
  askConfirm(
    '强制下线此 License',
    `确认让 License #${id} 下的所有设备下线？所有席位会立即释放，旧会话失效。设备需重新注册才能接入，已启用设备认证的产品还需要恢复码。绑定和到期时间保持不变，同一设备上的其他授权不受影响。`,
    '确认下线',
    () => api.forceOfflineLicense(id),
  );
}

function confirmRevokeLicense(license: LicenseData) {
  askConfirm('吊销 License', `确认吊销 License #${license.id}？吊销后客户端注册和心跳会被拒绝。`, '确认吊销', () => api.revokeLicense(license.id));
}

function confirmDeleteLicense(license: LicenseData) {
  askConfirm('删除 License', `确认删除 License #${license.id}？该操作不可撤销。`, '确认删除', () => api.deleteLicense(license.id));
}

function confirmCleanLicenseBindings(id: number) {
  askConfirm('清理绑定', `确认清理 License #${id} 的绑定关系？`, '确认清理', () => api.cleanLicenseBindings(id));
}

onMounted(() => {
  window.addEventListener('pagehide', clearIssued);
  void loadLicenses();
});
onUnmounted(() => {
  window.removeEventListener('pagehide', clearIssued);
  clearIssued();
});
</script>

<template>
  <section class="page">
    <div class="page-head">
      <div>
        <h1>License 管理</h1>
        <p>围绕授权列表执行创建、筛选、编辑、续期和状态操作。</p>
      </div>
      <button v-if="isManager" class="primary-button" type="button" @click="showCreate = !showCreate">
        <Plus :size="16" />
        新增授权
      </button>
    </div>

    <p v-if="error" class="alert bad">{{ error }}</p>

    <div v-if="showCreate" class="grid two">
      <form class="panel form-panel" @submit.prevent="createLicense()">
        <h2>新增 License</h2>
        <div class="grid two compact">
          <label>产品 ID<input v-model.number="createForm.product_id" type="number" min="1" required /></label>
          <label>有效小时<input v-model.number="createForm.validity_hours" type="number" min="1" required /></label>
          <label>最大节点<input v-model.number="createForm.max_nodes" type="number" min="0" /></label>
          <label>最大并发<input v-model.number="createForm.max_concurrent" type="number" min="0" /></label>
        </div>
        <label>功能掩码<input v-model="createForm.feature_mask" placeholder="例如 tier.pro，留空表示无附加功能" /></label>
        <label>备注<input v-model="createForm.remark" /></label>
        <button class="primary-button" type="submit" :disabled="issuing"><KeyRound :size="16" /> 创建</button>
      </form>

      <form class="panel form-panel" @submit.prevent="createLicense(true)">
        <h2>批量创建</h2>
        <div class="grid two compact">
          <label>产品 ID<input v-model.number="batchForm.product_id" type="number" min="1" required /></label>
          <label>数量<input v-model.number="batchForm.count" type="number" min="1" max="1000" required /></label>
          <label>有效小时<input v-model.number="batchForm.validity_hours" type="number" min="1" required /></label>
          <label>最大节点<input v-model.number="batchForm.max_nodes" type="number" min="0" /></label>
          <label>最大并发<input v-model.number="batchForm.max_concurrent" type="number" min="0" /></label>
        </div>
        <label>功能掩码<input v-model="batchForm.feature_mask" placeholder="例如 tier.pro，留空表示无附加功能" /></label>
        <label>备注<input v-model="batchForm.remark" /></label>
        <button class="primary-button" type="submit" :disabled="issuing">批量创建</button>
      </form>
    </div>

    <LicenseArchive v-if="isManager" @archived="loadLicenses" />

    <section class="panel license-list">
      <div class="panel-head">
        <h2>License 列表</h2>
        <button class="icon-button" title="刷新 License 列表" @click="loadLicenses"><RefreshCw :size="16" /></button>
      </div>
      <div class="filters">
        <label>产品 ID<input v-model.number="filters.product_id" type="number" min="1" /></label>
        <label>状态
          <select v-model.number="filters.status">
            <option :value="undefined">全部</option>
            <option :value="0">未激活</option>
            <option :value="1">已激活</option>
            <option :value="2">已过期</option>
            <option :value="3">已吊销</option>
          </select>
        </label>
        <label>Key 尾号<input v-model="filters.license_key_suffix" maxlength="4" autocomplete="off" placeholder="末尾 1 至 4 位" /></label>
        <label>页码<input v-model.number="filters.page" type="number" min="1" /></label>
        <label>每页<input v-model.number="filters.page_size" type="number" min="1" max="200" /></label>
        <button class="primary-button" type="button" @click="loadLicenses">筛选</button>
      </div>
      <table>
        <thead>
          <tr>
            <th>ID</th>
            <th>产品</th>
            <th>Key 尾号</th>
            <th>状态</th>
            <th>绑定 / 上限</th>
            <th>并发</th>
            <th>功能掩码</th>
            <th>有效小时</th>
            <th>激活时间</th>
            <th>到期时间</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="license in licenses" :key="license.id">
            <td>{{ license.id }}</td>
            <td>{{ license.product_id }}</td>
            <td>{{ license.license_key_hint || '****' }}</td>
            <td><StatusBadge :label="licenseStatusLabel(license.status)" :tone="statusTone(license.status, 'license')" /></td>
            <td>{{ license.current_node_count ?? '-' }} / {{ license.max_nodes === 0 ? '不限' : license.max_nodes }}</td>
            <td>{{ license.max_concurrent === 0 ? '不限' : license.max_concurrent }}</td>
            <td class="feature-mask">{{ license.feature_mask || '无' }}</td>
            <td>{{ license.validity_hours }}</td>
            <td>{{ formatDate(license.activated_at) }}</td>
            <td>{{ formatDate(license.expired_at) }}</td>
            <td>
              <div v-if="canOperate" class="button-row wrap">
                <button class="secondary-button" type="button" @click="openLicenseDialog(license)"><Edit3 :size="15" /> {{ isManager ? '编辑' : '办理续期' }}</button>
                <button v-if="controlEnabled" class="secondary-button" type="button" @click="scopeLicenseId = license.id">远控范围</button>
                <button v-if="isManager" class="secondary-button" type="button" @click="recoveryLicense = license">设备恢复码</button>
                <button class="secondary-button" type="button" @click="confirmForceOffline(license)">强制下线</button>
                <button v-if="isManager" class="danger-button" type="button" @click="confirmRevokeLicense(license)">吊销</button>
                <button v-if="isManager" class="secondary-button" type="button" @click="run(() => api.restoreLicense(license.id), true)">恢复</button>
                <button v-if="isManager" class="danger-button" type="button" @click="confirmDeleteLicense(license)"><Trash2 :size="15" /> 删除</button>
              </div>
            </td>
          </tr>
          <tr v-if="!licenses.length">
            <td colspan="11" class="empty-cell">{{ loading ? '加载中' : '暂无 License' }}</td>
          </tr>
        </tbody>
      </table>
    </section>

    <div v-if="issued.length" class="modal-backdrop">
      <section class="modal-panel form-panel" role="dialog" aria-modal="true" aria-labelledby="issued-title">
        <h2 id="issued-title">保存新签发的 License Key（{{ issued.length }}）</h2>
        <p>完整 Key 仅在此显示一次，关闭后无法再次查看。请先安全保存并交付。</p>
        <button v-if="issued.length > 1" class="secondary-button" type="button" @click="copyAllIssued">
          <Copy :size="14" /> 复制全部 ID 和 Key
        </button>
        <div v-for="license in issued" :key="license.id" class="button-row wrap">
          <strong>#{{ license.id }}</strong>
          <span class="feature-mask">功能掩码 {{ license.feature_mask || '无' }}</span>
          <code>{{ license.license_key }}</code>
          <button class="secondary-button" type="button" @click="copyKey(license.license_key)">
            <Copy :size="14" /> 复制
          </button>
        </div>
        <button class="primary-button" type="button" @click="clearIssued">已保存，关闭</button>
      </section>
    </div>

    <div v-if="licenseDialogOpen" class="modal-backdrop" @click.self="closeLicenseDialog">
      <form class="modal-panel form-panel" :inert="confirmDialog.open" @submit.prevent="saveLicense">
        <div class="modal-head">
          <h2>{{ isManager ? '编辑' : '续期' }} License #{{ editForm.id }}</h2>
          <button class="icon-button" type="button" title="关闭" @click="closeLicenseDialog"><X :size="16" /></button>
        </div>
        <div v-if="isManager" class="grid two compact">
          <label>最大节点<input v-model.number="editForm.max_nodes" type="number" min="0" required /></label>
          <label>最大并发<input v-model.number="editForm.max_concurrent" type="number" min="0" required /></label>
        </div>
        <p
          v-if="selected && editForm.max_concurrent > 0 && (!selected.max_concurrent || editForm.max_concurrent < selected.max_concurrent)"
          class="alert" role="status"
        >
          保存后若在线设备超出上限，将保留本次最早上线的 {{ editForm.max_concurrent }} 台设备，其余设备释放席位，绑定不变。
        </p>
        <label v-if="isManager">客户端功能掩码<input v-model="editForm.feature_mask" placeholder="不影响远控服务范围" /></label>
        <label v-if="isManager">备注<input v-model="editForm.remark" /></label>

        <div class="section-divider"></div>
        <h2 v-if="isManager">续期与清理</h2>
        <label>续期小时
          <input v-model.number="renewForm.extra_hours" type="number" placeholder="正数续期，负数缩期" :disabled="renewing"
                 @keydown.enter.prevent="!$event.repeat && requestRenewal()" />
        </label>
        <div class="button-row wrap">
          <button v-if="isManager" class="primary-button" type="submit"><Save :size="16" /> 保存修改</button>
          <button class="primary-button" type="button" :disabled="renewing || loading || !renewForm.extra_hours" @click="requestRenewal">续期</button>
          <button v-if="isManager" class="danger-button" type="button" @click="confirmCleanLicenseBindings(renewForm.id)">清理绑定</button>
        </div>
      </form>
    </div>

    <AccessSecurityDialog
      v-if="recoveryLicense"
      :key="recoveryLicense.id"
      :product-id="recoveryLicense.product_id"
      :license-id="recoveryLicense.id"
      @close="recoveryLicense = null"
    />
    <LicenseServiceScope
      v-if="controlEnabled && scopeLicenseId"
      :key="scopeLicenseId"
      :license-id="scopeLicenseId"
      @close="scopeLicenseId = null"
    />
    <ConfirmDialog
      :open="confirmDialog.open"
      :title="confirmDialog.title"
      :message="confirmDialog.message"
      :confirm-label="confirmDialog.confirmLabel"
      @confirm="confirmDangerAction"
      @cancel="closeConfirm"
    />
  </section>
</template>

<style scoped>
.license-list {
  overflow-x: auto;
}

.feature-mask {
  max-width: 18rem;
  overflow-wrap: anywhere;
}

.license-list th {
  white-space: nowrap;
}
</style>
