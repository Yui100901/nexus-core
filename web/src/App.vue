<script setup lang="ts">
import { computed, onUnmounted, ref } from 'vue';
import { RouterLink, RouterView, useRoute } from 'vue-router';
import {
  Activity,
  Boxes,
  ClipboardList,
  Cpu,
  Gauge,
  KeyRound,
  Network,
  PlugZap,
  RefreshCw,
  Save,
} from 'lucide-vue-next';
import {
  activeApiBase, credentialsAllowed, getApiBase, invalidateApiClient, setApiBase, api,
  getAdminToken, setAdminToken, clearAdminToken, adminReady, controlEnabled,
  adminName, adminRole, isManager, otpPrompt,
} from './api/client';
import AdminOTP from './components/AdminOTP.vue';
import ToastHost from './components/ToastHost.vue';
import { notifyError, notifySuccess } from './composables/useToast';

const apiBase = ref(activeApiBase);
const route = useRoute();
const switching = ref(false);
const loginToken = ref('');
const verifying = ref(false);
const loginError = ref('');
const health = ref<'idle' | 'ok' | 'bad'>('idle');
const healthMessage = ref('未检测');

const navItems = [
  { to: '/', label: '仪表盘', icon: Gauge },
  { to: '/products', label: '产品', icon: Boxes },
  { to: '/licenses', label: 'License', icon: KeyRound },
  { to: '/nodes', label: '节点', icon: Network },
  { to: '/control', label: '控制', icon: Cpu },
  { to: '/access-lab', label: '接入调试', icon: PlugZap },
  { to: '/audit', label: '审计', icon: ClipboardList },
];

const roleLabels = { viewer: '只读', operator: '运营', admin: '管理员' };
const restricted = ['/audit', '/control', '/access-lab'];
const visibleNav = computed(() => navItems.filter(item => isManager.value || !restricted.includes(item.to)));

function reloadIfChanged() {
  if (switching.value || activeApiBase === getApiBase()) return;
  switching.value = true;
  invalidateApiClient();
  // Start a fresh page so even previously captured callbacks and dialogs
  // cannot reuse the new API address.
  window.location.reload();
}

window.addEventListener('storage', reloadIfChanged);
window.addEventListener('pageshow', reloadIfChanged);
onUnmounted(() => {
  window.removeEventListener('storage', reloadIfChanged);
  window.removeEventListener('pageshow', reloadIfChanged);
});

function saveApiBase() {
  reloadIfChanged();
  if (switching.value) return;
  try {
    setApiBase(apiBase.value);
  } catch {
    notifyError('保存失败，非本机 API 必须使用 HTTPS。请检查地址和浏览器存储权限。');
    return;
  }
  reloadIfChanged();
  if (!switching.value) {
    apiBase.value = activeApiBase;
    notifySuccess('API 地址已保存');
  }
}

async function login(token: string) {
  if (verifying.value || !token.trim()) return;
  verifying.value = true;
  loginError.value = '';
  loginToken.value = '';
  try {
    await setAdminToken(token);
  } catch {
    loginError.value = '验证失败，请检查管理员令牌和 API 地址。';
  } finally {
    verifying.value = false;
  }
}

async function checkHealth() {
  try {
    const data = await api.health();
    health.value = data.status === 'ok' ? 'ok' : 'bad';
    healthMessage.value = data.status;
  } catch (err) {
    health.value = 'bad';
    healthMessage.value = err instanceof Error ? err.message : '连接失败';
    notifyError(healthMessage.value);
  }
}

checkHealth();
void login(getAdminToken());
</script>

<template>
  <p v-if="switching" role="status">正在切换 API 环境…</p>
  <div v-else class="app-shell">
    <aside class="sidebar">
      <div class="brand">
        <Activity :size="24" />
        <div>
          <strong>Nexus Core</strong>
          <span>License 管理台</span>
        </div>
      </div>

      <nav class="nav-list">
        <RouterLink v-for="item in visibleNav" :key="item.to" :to="item.to" class="nav-item">
          <component :is="item.icon" :size="18" />
          <span>{{ item.label }}</span>
        </RouterLink>
      </nav>
    </aside>

    <main class="main-pane">
      <header class="topbar">
        <div class="api-config">
          <label for="apiBase">API</label>
          <input id="apiBase" v-model="apiBase" type="text" />
          <button class="icon-button" type="button" title="保存 API 地址" @click="saveApiBase">
            <Save :size="16" />
          </button>
          <button class="icon-button" type="button" title="检测服务健康状态" @click="checkHealth">
            <RefreshCw :size="16" />
          </button>
        </div>
        <div class="button-row">
          <div class="health-pill" :class="health">
            <span></span>
            {{ healthMessage }}
          </div>
          <span v-if="adminReady && adminName">{{ adminName }} · {{ roleLabels[adminRole] }}</span>
          <button v-if="adminReady" type="button" class="secondary-button" @click="clearAdminToken">退出管理</button>
        </div>
      </header>

      <section v-if="!credentialsAllowed" class="page">
        <p class="alert bad" role="alert">管理台和 API 均须使用 HTTPS 或本机地址。请检查页面地址及上方的 API 地址。</p>
      </section>
      <section v-else-if="!adminReady && route.name !== 'access-lab'" class="page">
        <form class="panel form-panel wide-form" @submit.prevent="login(loginToken)">
          <h1>管理员登录</h1>
          <p>确认目标服务为 {{ activeApiBase }}。令牌仅保存在当前标签页，切换服务后需重新登录。</p>
          <label>管理员令牌
            <input v-model="loginToken" type="password" required autocomplete="off" :disabled="verifying" />
          </label>
          <p v-if="apiBase !== activeApiBase" class="alert bad">请先保存 API 地址。</p>
          <p v-if="loginError" class="alert bad" role="alert">{{ loginError }}</p>
          <button class="primary-button" :disabled="verifying || !loginToken.trim() || apiBase !== activeApiBase" type="submit">
            {{ verifying ? '正在验证…' : '登录' }}
          </button>
        </form>
      </section>
      <section v-else-if="!isManager && restricted.includes(route.path)" class="page">
        <p>当前角色无法访问此页面。</p>
      </section>
      <section v-else-if="route.name === 'control' && !controlEnabled" class="page">
        <h1>节点控制未启用</h1>
        <p>当前服务已关闭远程控制，其他管理功能仍然可用。</p>
      </section>
      <p v-else-if="verifying" role="status">正在验证管理员身份…</p>
      <!-- Reset the public access form and any issued node token on logout. -->
      <RouterView v-else :key="adminReady ? 'admin' : 'guest'" />
    </main>
    <AdminOTP v-if="otpPrompt" :target="otpPrompt.target" />
    <ToastHost />
  </div>
</template>
