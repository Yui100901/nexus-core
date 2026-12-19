<script setup lang="ts">
import { reactive, ref, watch } from 'vue';
import { api } from '../api/client';
import type { ArchivedLicense, LicenseCleanupPreview } from '../api/types';
import { errorMessage } from '../composables/useToast';
import { formatDate, licenseStatusLabel } from '../utils/status';
import ResultPanel from './ResultPanel.vue';

const emit = defineEmits<{ archived: [] }>();
const mode = ref<'preview' | 'history' | null>(null);
const busy = ref(false);
const error = ref('');
const scope = reactive({ productId: undefined as number | undefined, all: false, revoked: false, cutoff: '' });
const preview = ref<LicenseCleanupPreview>();
const confirmed = ref(false);
const result = ref('');
const pageSize = 10;
const filter = ref<number>();
const page = ref(1);
const rows = ref<ArchivedLicense[]>([]);
const details = ref<{ id: number; title: string; page: number; rows: unknown[] }>();

function resetPreview() {
  preview.value = undefined;
  confirmed.value = false;
  result.value = '';
  error.value = '';
}
watch(scope, resetPreview);

async function run(action: () => Promise<void>) {
  if (busy.value) return;
  busy.value = true;
  error.value = '';
  try {
    await action();
  } catch (err) {
    error.value = errorMessage(err);
  } finally {
    busy.value = false;
  }
}

function show(target: 'preview' | 'history') {
  resetPreview();
  mode.value = mode.value === target ? null : target;
  if (mode.value === 'history') loadHistory(1);
}

function loadPreview() {
  resetPreview();
  void run(async () => {
    preview.value = await api.previewLicenseCleanup({
      product_id: scope.all ? undefined : scope.productId, all_products: scope.all,
      include_revoked: scope.revoked, cutoff: new Date(scope.cutoff).toISOString(),
    });
  });
}

function archive() {
  const ticket = preview.value;
  if (!ticket || !confirmed.value || ticket.expired + ticket.revoked === 0) return;
  resetPreview();
  void run(async () => {
    const counts = await api.cleanInvalidLicenses(ticket.preview_id);
    result.value = `已归档 ${counts.processed} 条，跳过 ${counts.skipped} 条，失败 ${counts.failed} 条`;
    emit('archived');
  });
}

function loadHistory(target: number) {
  details.value = undefined;
  rows.value = [];
  void run(async () => {
    rows.value = await api.archivedLicenses({ license_id: filter.value || undefined, page: target, page_size: pageSize });
    page.value = target;
  });
}

function loadDetails(id: number, title: string, target = 1) {
  void run(async () => {
    const events = title === '续期记录'
      ? await api.archivedRenewals(id, target, pageSize)
      : await api.auditLogs({ resource_type: 'license', resource_id: id, page: target, page_size: pageSize });
    details.value = { id, title, page: target, rows: events };
  });
}
</script>

<template>
  <div class="button-row wrap">
    <button type="button" class="secondary-button" :disabled="busy" :aria-expanded="mode === 'preview'" @click="show('preview')">批量归档授权</button>
    <button type="button" class="secondary-button" :disabled="busy" :aria-expanded="mode === 'history'" @click="show('history')">历史授权</button>
  </div>
  <section v-if="mode" class="panel form-panel archive">
    <p v-if="error" class="alert bad" role="alert">{{ error }}</p>
    <template v-if="mode === 'preview'">
      <h2>批量归档授权</h2>
      <p>范围独立于列表筛选。过期授权按到期时间，吊销授权按最后更新时间判断。只归档严格早于截止时间的记录，每批最多 500 条。</p>
      <form class="filters" @submit.prevent="loadPreview">
        <label v-if="!scope.all">归档产品 ID<input v-model.number="scope.productId" type="number" min="1" required :disabled="busy" /></label>
        <label class="check"><input v-model="scope.all" type="checkbox" :disabled="busy" />跨全部产品</label>
        <label>截止时间（本地）<input v-model="scope.cutoff" type="datetime-local" required :disabled="busy" /></label>
        <label class="check"><input v-model="scope.revoked" type="checkbox" :disabled="busy" />纳入已吊销授权</label>
        <button type="submit" class="primary-button" :disabled="busy">预览归档</button>
      </form>
      <template v-if="preview">
        <strong>{{ preview.all_products ? '跨全部产品' : `产品 #${preview.product_id}` }} · 早于 {{ formatDate(preview.cutoff) }} · {{ preview.include_revoked ? '纳入吊销' : '排除吊销' }}</strong>
        <p>本批已过期 {{ preview.expired }} 条，已吊销 {{ preview.revoked }} 条。另有 {{ preview.deferred }} 条需下次预览。预览有效至 {{ formatDate(preview.expires_at) }}。</p>
        <label v-if="preview.expired + preview.revoked" class="check">
          <input v-model="confirmed" type="checkbox" :disabled="busy" />我确认归档后将清除绑定，原授权不能续期或恢复。再次授权须发新 Key 并重新注册。
        </label>
        <div><button class="danger-button" type="button" :disabled="busy || !confirmed" @click="archive">确认归档本批</button></div>
      </template>
      <strong v-if="result" role="status">{{ result }}</strong>
    </template>
    <template v-else>
      <h2>历史授权（只读）</h2>
      <form class="filters" @submit.prevent="loadHistory(1)">
        <label>原授权 ID<input v-model.number="filter" type="number" min="1" :disabled="busy" /></label>
        <button class="primary-button" type="submit" :disabled="busy">查询历史</button>
        <button class="secondary-button" type="button" :disabled="busy || page === 1" @click="loadHistory(page - 1)">上一页</button>
        <button class="secondary-button" type="button" :disabled="busy || rows.length !== pageSize" @click="loadHistory(page + 1)">下一页</button>
      </form>
      <p v-if="!busy && !rows.length">没有匹配的历史授权。</p>
      <table v-if="rows.length">
        <thead><tr><th>原 ID</th><th>产品</th><th>Key 尾号</th><th>归档前状态</th><th>归档时间</th><th>历史</th></tr></thead>
        <tbody>
          <tr v-for="row in rows" :key="row.id">
            <td>{{ row.id }}</td><td>{{ row.product_id }}</td><td>{{ row.license_key_hint }}</td>
            <td>{{ licenseStatusLabel(row.status) }}</td><td>{{ formatDate(row.archived_at) }}</td>
            <td class="button-row">
              <button class="secondary-button" type="button" :disabled="busy" @click="loadDetails(row.id, '续期记录')">续期记录</button>
              <button class="secondary-button" type="button" :disabled="busy" @click="loadDetails(row.id, '审计日志')">审计日志</button>
            </td>
          </tr>
        </tbody>
      </table>
      <template v-if="details">
        <p>续期记录仅含提供操作 ID 的请求，其他续期可查审计日志。</p>
        <ResultPanel :title="`#${details.id} ${details.title} · 第 ${details.page} 页`" :value="details.rows" />
        <div class="button-row">
          <button class="secondary-button" type="button" :disabled="busy || details.page === 1" @click="loadDetails(details.id, details.title, details.page - 1)">上一页记录</button>
          <button class="secondary-button" type="button" :disabled="busy || details.rows.length !== pageSize" @click="loadDetails(details.id, details.title, details.page + 1)">下一页记录</button>
        </div>
      </template>
    </template>
  </section>
</template>

<style scoped>
.archive { overflow-x: auto; }
.archive p { margin: 0; line-height: 1.6; }
.check { display: flex; align-items: center; }
.check input { width: 16px; min-width: 16px; height: 16px; }
</style>
