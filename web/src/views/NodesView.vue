<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue';
import { Ban, Edit3, Link2, Play, Plus, PowerOff, RefreshCw, RotateCcw, Save, ShieldCheck, Trash2, X } from 'lucide-vue-next';
import { api, controlEnabled, isManager, canOperate } from '../api/client';
import type { ControlCommandData, NodeCapabilityData, NodeData } from '../api/types';
import ConfirmDialog from '../components/ConfirmDialog.vue';
import JsonEditor from '../components/JsonEditor.vue';
import StatusBadge from '../components/StatusBadge.vue';
import { errorMessage, notifyError, notifySuccess } from '../composables/useToast';
import { controlCommandStatusLabel, enabledStatusLabel, prettyJson, nodeStatusLabel, statusTone } from '../utils/status';

const loading = ref(false);
const submitting = ref(false);
let listRevision = 0;
const error = ref('');
const nodes = ref<NodeData[]>([]);
const selected = ref<NodeData | null>(null);
const showCreate = ref(false);
const nodeDialogOpen = ref(false);
const serviceLoading = ref(false);
const nodeCapabilities = ref<NodeCapabilityData[]>([]);
const nodeServiceCounts = reactive<Record<number, number>>({});

const filters = reactive({ device_code: '', status: undefined as number | undefined, page: 1, page_size: 20 });
const createForm = reactive({ device_code: 'demo-node-001', metadata: '{\n  "os": "windows"\n}' });
const editForm = reactive({ id: 0, device_code: '', metadata: '{}' });
const bindingForm = reactive({ node_id: 0, license_id: 1 });
const banReason = ref('');
const offlineReason = ref('');
const statusBusy = computed(() => submitting.value || loading.value || !!error.value);
const statusActions = [
  { key: 'ban', label: '封禁', icon: Ban, from: [0, 1, 3], style: 'danger-button' },
  { key: 'unban', label: '解封', icon: ShieldCheck, from: [2], style: 'primary-button' },
  { key: 'offline', label: '强制下线', icon: PowerOff, from: [0, 1], style: 'danger-button' },
  { key: 'restore', label: '恢复上线', icon: RotateCcw, from: [3], style: 'primary-button' },
] as const;

function actionsFor(node: NodeData) {
  return statusActions.filter(action => action.from.some(status => status === node.status));
}
const commandPayloads = ref<Record<number, string>>({});
const commandResults = ref<Record<number, ControlCommandData | undefined>>({});
const pendingCommands = reactive(new Set<number>());
let capabilityRevision = 0;
const confirmDialog = reactive({
  open: false,
  title: '',
  message: '',
  confirmLabel: '确认执行',
  action: null as null | (() => Promise<unknown>),
});

async function run<T>(action: () => Promise<T>, success?: (data: T) => string) {
  if (submitting.value) return false;
  submitting.value = true;
  try {
    const result = await action();
    await loadNodes();
    if (error.value) notifyError('操作已完成，但节点列表刷新失败，请手动刷新');
    else notifySuccess(success?.(result));
    return true;
  } catch (err) {
    const message = errorMessage(err);
    await loadNodes();
    if (message === 'node status does not allow this operation') {
      notifyError(error.value ? '节点状态已变化，请手动刷新' : '节点状态已变化，已刷新可用操作');
    } else {
      notifyError(message);
    }
    return false;
  } finally {
    submitting.value = false;
  }
}

function askConfirm<T>(title: string, message: string, confirmLabel: string, action: () => Promise<T>, success?: (data: T) => string) {
  confirmDialog.title = title;
  confirmDialog.message = message;
  confirmDialog.confirmLabel = confirmLabel;
  confirmDialog.action = () => run(action, success);
  confirmDialog.open = true;
}

function closeConfirm() {
  confirmDialog.open = false;
  confirmDialog.action = null;
}

async function confirmDangerAction() {
  const action = confirmDialog.action;
  closeConfirm();
  if (action) await action();
}

async function loadNodes() {
  const revision = ++listRevision;
  loading.value = true;
  error.value = '';
  try {
    const rows = await api.listNodes(filters);
    if (revision !== listRevision) return;
    nodes.value = rows;
    if (selected.value) {
      const fresh = rows.find(node => node.id === selected.value?.id);
      if (!fresh) {
        closeNodeDialog();
      } else {
        if (selected.value.status !== fresh.status) {
          banReason.value = '';
          offlineReason.value = '';
        }
        selected.value = fresh;
      }
    }
    await loadNodeServiceCounts(revision);
  } catch (err) {
    if (revision === listRevision) error.value = errorMessage(err, '加载失败');
  } finally {
    if (revision === listRevision) loading.value = false;
  }
}

async function loadNodeServiceCounts(revision: number) {
  const nodeIDs = new Set(nodes.value.map((node) => node.id));
  for (const key of Object.keys(nodeServiceCounts)) {
    delete nodeServiceCounts[Number(key)];
  }
  if (!nodeIDs.size || !controlEnabled.value) return;
  try {
    const capabilities = await api.listNodeCapabilities({ page: 1, page_size: 500 });
    if (revision !== listRevision) return;
    for (const capability of capabilities) {
      if (nodeIDs.has(capability.node_id) && capability.status === 1) {
        nodeServiceCounts[capability.node_id] = (nodeServiceCounts[capability.node_id] || 0) + 1;
      }
    }
  } catch {
    if (revision !== listRevision) return;
    for (const node of nodes.value) {
      nodeServiceCounts[node.id] = 0;
    }
  }
}

function parseJson(text: string) {
  return JSON.parse(text || '{}');
}

function defaultValueForField(field: Record<string, unknown>) {
  if ('default' in field) return field.default;
  switch (field.type) {
    case 'integer':
    case 'number':
      return 0;
    case 'boolean':
      return false;
    case 'array':
      return [];
    case 'object':
      return {};
    default:
      return '';
  }
}

function defaultPayloadForCapability(capability: NodeCapabilityData) {
  const schema = capability.schema as { fields?: Record<string, Record<string, unknown>> };
  const fields = schema?.fields;
  if (!fields || typeof fields !== 'object') return '{}';
  const payload: Record<string, unknown> = {};
  for (const [key, field] of Object.entries(fields)) {
    const source = typeof field.source === 'string' && field.source ? field.source : key;
    payload[source] = defaultValueForField(field);
  }
  return prettyJson(payload);
}

// Invalidate in-flight capability, result and error handlers, including a
// reopen of the same node. Node ID alone cannot distinguish those requests.
function resetCapabilities() {
  capabilityRevision++;
  nodeCapabilities.value = [];
  commandPayloads.value = {};
  commandResults.value = {};
  pendingCommands.clear();
  serviceLoading.value = false;
}

onBeforeUnmount(() => {
  listRevision++;
  resetCapabilities();
});

async function loadNodeCapabilities() {
  resetCapabilities();
  const revision = capabilityRevision;
  const nodeID = selected.value?.id;
  if (!nodeDialogOpen.value || !nodeID) return;
  serviceLoading.value = true;
  try {
    const capabilities = await api.listNodeCapabilities({ node_id: nodeID, page: 1, page_size: 100 });
    if (revision !== capabilityRevision) return;
    if (capabilities.some(item => item.node_id !== nodeID)) {
      throw new Error('服务与当前节点不匹配，请刷新可用服务');
    }
    for (const capability of capabilities) {
      commandPayloads.value[capability.id] = defaultPayloadForCapability(capability);
    }
    nodeCapabilities.value = capabilities;
  } catch (err) {
    if (revision === capabilityRevision) notifyError(errorMessage(err, '加载节点服务失败'));
  } finally {
    if (revision === capabilityRevision) serviceLoading.value = false;
  }
}

function fillNodeForms(node: NodeData) {
  selected.value = node;
  editForm.id = node.id;
  editForm.device_code = node.device_code;
  editForm.metadata = prettyJson(node.metadata || '{}');
  bindingForm.node_id = node.id;
  banReason.value = '';
  offlineReason.value = '';
}

function openNodeDialog(node: NodeData) {
  fillNodeForms(node);
  nodeDialogOpen.value = true;
  if (controlEnabled.value) void loadNodeCapabilities();
}

function closeNodeDialog() {
  resetCapabilities();
  selected.value = null;
  nodeDialogOpen.value = false;
}

async function createNode() {
  const ok = await run(() => api.createNode({ device_code: createForm.device_code, metadata: createForm.metadata }));
  if (ok) showCreate.value = false;
}

async function saveNode() {
  const revision = capabilityRevision;
  const ok = await run(() => api.updateNode(editForm.id, { device_code: editForm.device_code || null, metadata: editForm.metadata }));
  if (ok && revision === capabilityRevision) closeNodeDialog();
}

async function runCapability(capability: NodeCapabilityData, refresh = false) {
  const revision = capabilityRevision;
  const nodeID = selected.value?.id;
  if (!nodeDialogOpen.value || !nodeID || editForm.id !== nodeID || capability.node_id !== nodeID
    || !nodeCapabilities.value.includes(capability) || capability.status !== 1) {
    notifyError('服务与当前节点不匹配，请刷新可用服务');
    return;
  }
  if (!refresh && (selected.value?.status !== 0 || statusBusy.value)) return;
  const id = capability.id;
  const last = commandResults.value[id];
  if (pendingCommands.has(id) || (refresh && !last)) return;
  pendingCommands.add(id);
  try {
    const command = refresh && last
      ? await api.getControlCommand(last.id)
      : await api.createControlCommand({
        node_id: nodeID,
        service_identifier: capability.service_identifier,
        payload: parseJson(commandPayloads.value[id] || '{}'),
      });
    if (revision !== capabilityRevision) return;
    if (command.node_id !== nodeID || command.service_identifier !== capability.service_identifier
      || (refresh && command.id !== last?.id)) {
      throw new Error('指令结果与当前服务不匹配，请刷新可用服务');
    }
    commandResults.value[id] = command;
    if (command.status === 6) {
      notifyError('设备绑定已失效，指令已停止等待回执');
    } else if (command.status === 4 || command.status === 5) {
      notifyError(command.error_message || `服务调用${controlCommandStatusLabel(command.status)}`);
    } else {
      notifySuccess(refresh ? '指令状态已刷新' : `已调用 ${capability.service_identifier}`);
    }
  } catch (err) {
    if (revision === capabilityRevision) notifyError(errorMessage(err));
  } finally {
    if (revision === capabilityRevision) pendingCommands.delete(id);
  }
}

function changeStatus(node: NodeData, action: typeof statusActions[number]['key'], inDialog = false) {
  if (statusBusy.value || !actionsFor(node).some(item => item.key === action)) return;
  const { id, device_code: code } = node;
  switch (action) {
    case 'ban': {
      const reason = inDialog ? banReason.value.trim() : '';
      askConfirm('封禁节点', `确认封禁节点「${code}」？显式解封前，该节点无法注册、发送心跳或执行控制命令。`, '确认封禁', () => api.banNode(id, reason || null));
      break;
    }
    case 'offline': {
      const reason = inDialog ? offlineReason.value.trim() : '';
      askConfirm('强制下线节点', `确认强制下线节点「${code}」？节点重新注册或管理员恢复上线后，才能继续发送心跳。`, '确认下线', () => api.forceOfflineNode(id, reason || null));
      break;
    }
    case 'unban':
      void run(() => api.unbanNode(id));
      break;
    case 'restore':
      void run(() => api.restoreOnlineNode(id));
      break;
  }
}

const deletionPolicy = '历史审计记录会保留。相同设备码可重新登记为新节点，原有授权绑定、控制凭据、控制能力和待执行指令均不会继承。';

function confirmDeleteNode(node: NodeData) {
  askConfirm('删除节点', `确认删除节点「${node.device_code}」？删除将解除该节点的全部绑定。${deletionPolicy}`, '确认删除', () => api.deleteNode(node.id));
}

function confirmUnbindNode(nodeID: number, licenseID: number) {
  askConfirm('解绑节点', `确认解除节点 #${nodeID} 与 License #${licenseID} 的绑定？`, '确认解绑', () => api.unbindNode(nodeID, licenseID));
}

function confirmCleanUnboundNodes() {
  askConfirm('清理无绑定节点', `确认删除所有无有效绑定的节点？${deletionPolicy}`, '确认清理',
    () => api.cleanUnboundNodes(), result => result?.deleted == null ? '清理已完成' : `已清理 ${result.deleted} 个无绑定节点`);
}

onMounted(loadNodes);
</script>

<template>
  <section class="page">
    <div class="page-head">
      <div>
        <h1>节点管理</h1>
        <p>围绕节点列表维护元数据、绑定关系、封禁状态和强制下线状态。</p>
      </div>
      <button v-if="isManager" class="primary-button" type="button" @click="showCreate = !showCreate">
        <Plus :size="16" />
        新增节点
      </button>
    </div>

    <p v-if="error" class="alert bad">{{ error }}</p>

    <section v-if="showCreate" class="panel form-panel drawer-panel">
      <h2>新增节点</h2>
      <div class="grid two compact">
        <label>设备码<input v-model="createForm.device_code" required /></label>
        <JsonEditor v-model="createForm.metadata" :rows="5" />
      </div>
      <div class="button-row">
        <button class="primary-button" type="button" @click="createNode"><Save :size="16" /> 保存</button>
        <button class="secondary-button" type="button" @click="showCreate = false">取消</button>
      </div>
    </section>

    <section class="panel">
      <div class="panel-head">
        <h2>节点列表</h2>
        <button class="icon-button" title="刷新节点列表" @click="loadNodes"><RefreshCw :size="16" /></button>
      </div>
      <div class="filters">
        <label>设备码<input v-model="filters.device_code" placeholder="模糊搜索" /></label>
        <label>状态
          <select v-model.number="filters.status">
            <option :value="undefined">全部</option>
            <option :value="0">正常</option>
            <option :value="1">离线</option>
            <option :value="2">封禁</option>
            <option :value="3">强制下线</option>
          </select>
        </label>
        <label>页码<input v-model.number="filters.page" type="number" min="1" /></label>
        <label>每页<input v-model.number="filters.page_size" type="number" min="1" max="200" /></label>
        <button class="primary-button" type="button" @click="loadNodes">筛选</button>
      </div>

      <table>
        <thead>
          <tr>
            <th>ID</th>
            <th>设备码</th>
            <th>状态</th>
            <th>服务</th>
            <th>元数据</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="node in nodes" :key="node.id">
            <td>{{ node.id }}</td>
            <td>{{ node.device_code }}</td>
            <td><StatusBadge :label="nodeStatusLabel(node.status)" :tone="statusTone(node.status, 'node')" /></td>
            <td>{{ controlEnabled ? nodeServiceCounts[node.id] || 0 : '未启用' }}</td>
            <td><code>{{ node.metadata || '{}' }}</code></td>
            <td>
              <div v-if="canOperate" class="button-row wrap">
                <button v-if="isManager" class="secondary-button" type="button" @click="openNodeDialog(node)"><Edit3 :size="15" /> 编辑</button>
                <button v-for="action in actionsFor(node)" :key="action.key" :class="action.style" type="button"
                  :disabled="statusBusy" @click="changeStatus(node, action.key)">
                  <component :is="action.icon" :size="15" /> {{ action.label }}
                </button>
                <button v-if="isManager" class="danger-button" type="button" @click="confirmDeleteNode(node)"><Trash2 :size="15" /> 删除</button>
              </div>
            </td>
          </tr>
          <tr v-if="!nodes.length">
            <td colspan="6" class="empty-cell">{{ loading ? '加载中' : '暂无节点' }}</td>
          </tr>
        </tbody>
      </table>
    </section>

    <div v-if="nodeDialogOpen && selected" class="modal-backdrop" @click.self="closeNodeDialog">
      <form class="modal-panel modal-panel-wide form-panel" @submit.prevent="saveNode">
        <div class="modal-head">
          <h2>编辑节点 #{{ editForm.id }}</h2>
          <button class="icon-button" type="button" title="关闭" @click="closeNodeDialog"><X :size="16" /></button>
        </div>
        <label>设备码<input v-model="editForm.device_code" /></label>
        <JsonEditor v-model="editForm.metadata" :rows="7" />

        <div class="section-divider"></div>
        <div class="panel-head compact-head">
          <h2>绑定与状态</h2>
          <StatusBadge :label="nodeStatusLabel(selected.status)" :tone="statusTone(selected.status, 'node')" />
        </div>
        <p v-if="error" class="alert bad">{{ error }}</p>
        <label>License ID<input v-model.number="bindingForm.license_id" type="number" min="1" /></label>
        <label v-if="actionsFor(selected).some(item => item.key === 'ban')">封禁原因<input v-model="banReason" /></label>
        <label v-if="actionsFor(selected).some(item => item.key === 'offline')">强制下线原因<input v-model="offlineReason" /></label>
        <div class="button-row wrap">
          <button class="primary-button" type="submit"><Save :size="16" /> 保存修改</button>
          <button class="primary-button" type="button" :disabled="statusBusy || selected.status !== 0" @click="run(() => api.bindNode(bindingForm.node_id, bindingForm.license_id))"><Link2 :size="16" /> 绑定</button>
          <button class="danger-button" type="button" @click="confirmUnbindNode(bindingForm.node_id, bindingForm.license_id)">解绑</button>
          <button v-for="action in actionsFor(selected)" :key="action.key" :class="action.style" type="button"
            :disabled="statusBusy" @click="changeStatus(selected, action.key, true)">
            <component :is="action.icon" :size="16" /> {{ action.label }}
          </button>
          <button class="danger-button" type="button" @click="confirmCleanUnboundNodes">清理无绑定节点</button>
        </div>

        <template v-if="controlEnabled">
          <div class="section-divider"></div>
          <div class="panel-head compact-head">
            <h2>可用服务</h2>
            <button class="icon-button" type="button" title="刷新可用服务" @click="loadNodeCapabilities()">
              <RefreshCw :size="16" />
            </button>
          </div>

          <div v-if="serviceLoading" class="empty-cell">服务加载中</div>
          <div v-else-if="!nodeCapabilities.length" class="empty-cell">该节点暂无可用服务</div>
          <div v-else class="service-list">
            <section v-for="capability in nodeCapabilities" :key="capability.id" class="service-card">
              <div class="service-card__head">
                <div>
                  <strong>{{ capability.service_identifier }}</strong>
                  <span>{{ capability.protocol }}{{ capability.endpoint ? ` · ${capability.endpoint}` : '' }}</span>
                </div>
                <StatusBadge :label="enabledStatusLabel(capability.status)" :tone="statusTone(capability.status, 'enabled')" />
              </div>

              <div class="grid two compact">
                <JsonEditor v-model="commandPayloads[capability.id]" :rows="8" />
                <div class="service-card__result">
                  <strong>能力 Schema</strong>
                  <pre>{{ prettyJson(capability.schema) }}</pre>
                  <template v-if="commandResults[capability.id]">
                    <div class="section-divider"></div>
                    <div class="button-row wrap">
                      <StatusBadge
                        :label="controlCommandStatusLabel(commandResults[capability.id]!.status)"
                        :tone="statusTone(commandResults[capability.id]!.status, 'command')"
                      />
                      <span>指令 #{{ commandResults[capability.id]!.id }}</span>
                    </div>
                    <pre>{{ prettyJson(commandResults[capability.id]) }}</pre>
                  </template>
                </div>
              </div>

              <div class="button-row wrap">
                <button class="primary-button" type="button" :disabled="statusBusy || selected.status !== 0 || capability.status !== 1 || pendingCommands.has(capability.id)" @click="runCapability(capability)">
                  <Play :size="16" /> 调用服务
                </button>
                <button class="secondary-button" type="button" :disabled="!commandResults[capability.id] || pendingCommands.has(capability.id)" @click="runCapability(capability, true)">
                  <RefreshCw :size="16" /> 刷新结果
                </button>
              </div>
            </section>
          </div>
        </template>
      </form>
    </div>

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
