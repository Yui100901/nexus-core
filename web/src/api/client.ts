import { computed, ref, shallowRef } from 'vue';
import type {
  AccessSecurity,
  DeviceGrant,
  ApiResponse,
  ArchivedLicense,
  AuditLog,
  ControlCommandData,
  ControlServiceData,
  HeartbeatResult,
  IssuedLicenseData,
  LicenseCleanupOptions,
  LicenseCleanupPreview,
  LicenseData,
  LicenseIssue,
  LicensePatch,
  LicenseServiceScopeData,
  ServiceScopeSelection,
  NodeCapabilityData,
  NodeData,
  NodeHeartbeat,
  OnlineSummary,
  ProductData,
  ProductStatus,
  ProductVersionData,
  RegisterResult,
  ReleasePlan,
} from './types';

const API_BASE_KEY = 'nexus-core-api-base';
const DEFAULT_API_BASE = 'http://localhost:8080';

function normalizeBase(value: string) {
  const url = new URL(value.trim() || DEFAULT_API_BASE, window.location.origin);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password || url.search || url.hash) {
    throw new Error('API 地址须使用 HTTP 或 HTTPS，不能包含凭据、查询参数或片段');
  }
  return url.href.replace(/\/+$/, '');
}

function allowsCredentials(address: string) {
  const { protocol, hostname } = new URL(address);
  // The URL parser normalizes IPv4 and bracketed IPv6 before comparison.
  return protocol === 'https:' || (protocol === 'http:' && (
    hostname === 'localhost' || hostname === '[::1]' || /^127(?:\.\d{1,3}){3}$/.test(hostname)
  ));
}

export function getApiBase() {
  try {
    return normalizeBase(localStorage.getItem(API_BASE_KEY) || DEFAULT_API_BASE);
  } catch {
    return DEFAULT_API_BASE;
  }
}

// A page and all its pending callbacks belong to one environment. A change in
// localStorage can invalidate the page, but must never retarget a request.
export const activeApiBase = getApiBase();
export const credentialsAllowed = allowsCredentials(window.location.href) && allowsCredentials(activeApiBase);
const requests = new AbortController();
const ADMIN_SESSION_KEY = 'nexus-core-admin-session';
export const adminReady = ref(false);
export const controlEnabled = ref(false);
type AdminRole = 'admin' | 'operator' | 'viewer';
type AdminSession = { control_enabled: boolean; role?: AdminRole; name?: string; otp_writes?: boolean };
export const adminName = ref('');
export const adminRole = ref<AdminRole>('admin');
export const isManager = computed(() => adminRole.value === 'admin');
export const canOperate = computed(() => adminRole.value !== 'viewer');
let otpWrites = false;
let sessionVersion = 0;

export const otpPrompt = shallowRef<{ target: string; resolve: (code?: string) => void }>();
export function finishOTP(code?: string) {
  const pending = otpPrompt.value;
  otpPrompt.value = undefined;
  pending?.resolve(code);
}

async function askOTP(target: string) {
  if (otpPrompt.value) throw new Error('请先完成当前二次验证');
  const code = await new Promise<string | undefined>(resolve => { otpPrompt.value = { target, resolve }; });
  if (!code || !/^[0-9]{6}$/.test(code)) throw new Error('已取消二次验证，操作未提交');
  return code;
}

export function getAdminToken(): string {
  try {
    const stored = sessionStorage.getItem(ADMIN_SESSION_KEY);
    if (!stored) return '';
    const session = JSON.parse(stored);
    if (session?.base === activeApiBase && typeof session.token === 'string') return session.token;
  } catch {
    // A corrupted or stale tab session must not be sent.
  }
  clearAdminToken();
  return '';
}

export function clearAdminToken() {
  finishOTP();
  adminName.value = '';
  adminRole.value = 'admin';
  otpWrites = false;
  sessionVersion++;
  adminReady.value = false;
  controlEnabled.value = false;
  try {
    sessionStorage.removeItem(ADMIN_SESSION_KEY);
  } catch {
    // A blocked storage API must not prevent logout or an environment reload.
  }
}

export async function setAdminToken(value: string) {
  const token = value.trim();
  clearAdminToken();
  if (!token) return;
  const session = await request<AdminSession>('/admin/session', {}, { role: 'verify', token });
  if (typeof session.control_enabled !== 'boolean') throw new Error('无法验证管理员身份，请核对服务端版本');
  if (session.role !== undefined || session.name !== undefined || session.otp_writes !== undefined) {
    if (!session.role || !['viewer', 'operator', 'admin'].includes(session.role) || !session.name ||
        session.otp_writes !== (session.role !== 'viewer')) throw new Error('无效的管理角色配置');
    adminName.value = session.name;
    adminRole.value = session.role;
    otpWrites = session.otp_writes;
  }
  sessionStorage.setItem(ADMIN_SESSION_KEY, JSON.stringify({ base: activeApiBase, token }));
  controlEnabled.value = session.control_enabled;
  adminReady.value = true;
}

export function invalidateApiClient() {
  requests.abort();
  clearAdminToken();
}

export function setApiBase(value: string) {
  const base = normalizeBase(value);
  if (!allowsCredentials(base)) throw new Error('非本机 API 必须使用 HTTPS');
  localStorage.setItem(API_BASE_KEY, base);
}

function withQuery(path: string, query?: Record<string, string | number | undefined | null>) {
  if (!query) return path;
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value !== undefined && value !== null && value !== '') {
      params.set(key, String(value));
    }
  }
  const text = params.toString();
  return text ? `${path}?${text}` : path;
}

type Credentials = { role: 'admin' | 'public' } | { role: 'verify' | 'node'; token: string };

async function request<T>(path: string, options: RequestInit = {}, auth: Credentials = { role: 'admin' }): Promise<T> {
  if (activeApiBase !== getApiBase()) {
    throw new Error('API 地址已更改，请刷新页面');
  }
  // Also protect users upgrading from a previously saved remote HTTP URL.
  if (!credentialsAllowed && path !== '/health') {
    throw new Error('管理台和 API 均须使用 HTTPS 或本机地址');
  }
  requests.signal.throwIfAborted();
  const version = sessionVersion;
  const headers = new Headers(options.headers);
  if (auth.role === 'admin') {
    const token = getAdminToken();
    if (!adminReady.value || !token) throw new Error('请先验证管理员身份');
    const method = options.method || 'GET';
    if (method !== 'GET' && path !== '/licenses/lookup') {
      if (!canOperate.value) throw new Error('当前账号仅可查看');
      if (otpWrites) {
        const code = await askOTP(method + ' ' + path.split('?')[0]);
        if (version !== sessionVersion || activeApiBase !== getApiBase() || getAdminToken() !== token) {
          throw new Error('会话已变更，操作未提交');
        }
        requests.signal.throwIfAborted();
        headers.set('X-Nexus-OTP', code);
      }
    }
    headers.set('Authorization', `Bearer ${token}`);
  } else if (auth.role === 'node' || auth.role === 'verify') {
    if (!auth.token.trim()) throw new Error('请输入令牌');
    headers.set('Authorization', `Bearer ${auth.token.trim()}`);
  }
  if (options.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }

  const response = await fetch(`${activeApiBase}${path}`, {
    ...options,
    credentials: 'omit',
    redirect: 'error',
    signal: requests.signal,
    headers,
  });

  if (response.status === 401 && auth.role === 'admin' && version === sessionVersion) {
    clearAdminToken();
    throw new Error('管理员认证已失效，请重新登录');
  }
  const text = await response.text();
  requests.signal.throwIfAborted();
  if (auth.role !== 'public' && version !== sessionVersion) throw new Error('会话已变更');
  let payload: ApiResponse<T> | null = null;
  if (text) {
    try {
      payload = JSON.parse(text) as ApiResponse<T>;
    } catch {
      throw new Error('服务返回了无效的响应');
    }
  }

  if (!response.ok || (payload && payload.code >= 400)) {
    throw new Error(payload?.message || response.statusText || '请求失败');
  }

  return (payload?.data ?? (payload as T)) as T;
}

function jsonBody(data: unknown): RequestInit {
  return { body: JSON.stringify(data) };
}

async function productSecurity(id: number, action?: 'enable' | 'rotate'): Promise<AccessSecurity> {
  const state = await request<AccessSecurity>(`/products/${id}/access-security`, {
    cache: 'no-store',
    ...(action ? { method: 'POST', ...jsonBody({ action, confirm: true }) } : {}),
  });
  if (!action && state?.enabled === false) return { enabled: false };
  if (state?.enabled !== true || state.profile?.product_id !== id) {
    throw new Error('无法核对产品接入配置');
  }
  // Export only the four public fields of the requested application.
  const { product_id, app_key, signing_key, encryption_key } = state.profile;
  if (![app_key, signing_key, encryption_key].every(key => typeof key === 'string' && key.trim())) {
    throw new Error('接入配置不完整');
  }
  return { enabled: true, profile: { product_id, app_key, signing_key, encryption_key } };
}

export const api = {
  health: () => request<{ status: string }>('/health', {}, { role: 'public' }),

  onlineSummary: () => request<OnlineSummary>('/monitor/online'),
  nodeHeartbeats: (query: { page?: number; page_size?: number }) =>
    request<NodeHeartbeat[]>(withQuery('/monitor/nodes/heartbeats', query)),
  auditLogs: (query: { resource_type?: string; resource_id?: number; action?: string; page?: number; page_size?: number }) =>
    request<AuditLog[]>(withQuery('/audit-logs', query)),

  productSecurity,
  createProduct: (data: { name: string; description?: string | null }) =>
    request<ProductData>('/products', { method: 'POST', ...jsonBody(data) }),
  listProducts: (query: { name?: string; status?: ProductStatus; page?: number; page_size?: number }) =>
    request<ProductData[]>(withQuery('/products', query)),
  getProduct: (id: number) => request<ProductData>(`/products/${id}`),
  updateProduct: (id: number, data: { name?: string | null; description?: string | null; status?: ProductStatus }) =>
    request<ProductData>(`/products/${id}`, { method: 'PATCH', ...jsonBody(data) }),
  deleteProduct: (id: number) => request<void>(`/products/${id}`, { method: 'DELETE' }),
  createProductVersion: (data: ReleasePlan & {
    product_id: number;
    version_code: string;
    description?: string | null;
  }) => request<ProductVersionData>('/products/versions', { method: 'POST', ...jsonBody(data) }),
  releaseVersion: (data: { product_id: number; version_id: number; release_date?: string }) =>
    request<number>('/products/versions/release', { method: 'POST', ...jsonBody(data) }),
  deprecateVersion: (data: { product_id: number; version_id: number }) =>
    request<void>('/products/versions/deprecate', { method: 'POST', ...jsonBody(data) }),
  deleteProductVersion: (data: { product_id: number; version_id: number }) =>
    request<void>('/products/versions/delete', { method: 'POST', ...jsonBody(data) }),
  setMinVersion: (data: { product_id: number; version_id: number }) =>
    request<void>('/products/min-supported-version', { method: 'POST', ...jsonBody(data) }),

  createLicense: (data: LicenseIssue) =>
    request<IssuedLicenseData>('/licenses', { method: 'POST', ...jsonBody(data) }),
  batchCreateLicenses: (data: LicenseIssue & { count: number }) =>
    request<IssuedLicenseData[]>('/licenses/batch', { method: 'POST', ...jsonBody(data) }),
  listLicenses: async ({ product_id, status, license_key_suffix, page, page_size }: {
    product_id?: number; status?: number; license_key_suffix?: string; page?: number; page_size?: number;
  }) => {
    if (license_key_suffix && !/^[a-zA-Z0-9]{1,4}$/.test(license_key_suffix)) {
      throw new Error('请输入 Key 末尾的 1 至 4 位字母或数字');
    }
    const rows = await request<LicenseData[]>(withQuery('/licenses', { product_id, status, license_key_suffix, page, page_size }));
    // Also discard any raw fields returned by servers still being upgraded.
    return rows.map(({ license_key: _, ...row }: LicenseData & { license_key?: string }) => row);
  },
  getLicense: (id: number) => request<LicenseData>(`/licenses/${id}`),
  getLicenseServiceScope: (id: number) => request<LicenseServiceScopeData>(`/licenses/${id}/service-scope`),
  replaceLicenseServiceScope: (id: number, selection: ServiceScopeSelection) =>
    request<LicenseServiceScopeData>(`/licenses/${id}/service-scope`, { method: 'PUT', ...jsonBody(selection) }),
  getLicenseByKey: (key: string) => request<LicenseData>('/licenses/lookup', { method: 'POST', ...jsonBody({ license_key: key }) }),
  updateLicense: (id: number, data: LicensePatch) =>
    request<string>(`/licenses/${id}`, { method: 'PATCH', ...jsonBody(data) }),
  async renewLicense(id: number, extra_hours: number) {
    // Keep an uncertain submission retryable even after a reload of this tab.
    const key = `nexus-core-renew:${activeApiBase}:${id}:${extra_hours}`;
    let operation_id = sessionStorage.getItem(key);
    if (!operation_id) {
      const bytes = crypto.getRandomValues(new Uint8Array(16));
      operation_id = 'admin-' + Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
      sessionStorage.setItem(key, operation_id);
    }
    const result = await request<string>(`/licenses/${id}/renew`, {
      method: 'POST', ...jsonBody({ extra_hours, operation_id }),
    });
    if (sessionStorage.getItem(key) === operation_id) sessionStorage.removeItem(key);
    return result;
  },
  issueDeviceGrant: (id: number, device_code: string) =>
    request<DeviceGrant>(`/licenses/${id}/device-grants`, {
      method: 'POST', cache: 'no-store', ...jsonBody({ device_code, confirm: true }),
    }),
  forceOfflineLicense: (id: number) => request<void>(`/licenses/${id}/force-offline`, { method: 'POST' }),
  revokeLicense: (id: number) => request<void>(`/licenses/${id}/revoke`, { method: 'POST' }),
  restoreLicense: (id: number) => request<LicenseData>(`/licenses/${id}/restore`, { method: 'POST' }),
  deleteLicense: (id: number) => request<string>(`/licenses/${id}`, { method: 'DELETE' }),
  cleanLicenseBindings: (id: number) => request<string>(`/licenses/${id}/bindings`, { method: 'DELETE' }),
  previewLicenseCleanup: (data: LicenseCleanupOptions) =>
    request<LicenseCleanupPreview>('/license-cleanups/preview', { method: 'POST', ...jsonBody(data) }),
  cleanInvalidLicenses: (preview_id: string) =>
    request<{ processed: number; skipped: number; failed: number }>('/license-cleanups/invalid', {
      method: 'DELETE', ...jsonBody({ preview_id, confirm: true }),
    }),
  archivedLicenses: (query: { license_id?: number; page: number; page_size: number }) =>
    request<ArchivedLicense[]>(withQuery('/license-cleanups/archived', query)),
  archivedRenewals: (id: number, page: number, page_size: number) =>
    request<Array<{ operation_id: string; extra_hours: number; created_at: string }>>(
      withQuery(`/license-cleanups/archived/${id}/renewals`, { page, page_size })),


  createNode: (data: { device_code: string; metadata?: string | null }) =>
    request<NodeData>('/nodes', { method: 'POST', ...jsonBody(data) }),
  listNodes: (query: { device_code?: string; status?: number; page?: number; page_size?: number }) =>
    request<NodeData[]>(withQuery('/nodes', query)),
  getNode: (id: number) => request<NodeData>(`/nodes/${id}`),
  getNodeByDeviceCode: (deviceCode: string) => request<NodeData>(`/node-devices/${encodeURIComponent(deviceCode)}`),
  updateNode: (id: number, data: { device_code?: string | null; metadata?: string | null }) =>
    request<NodeData>(`/nodes/${id}`, { method: 'PATCH', ...jsonBody(data) }),
  deleteNode: (id: number) => request<void>(`/nodes/${id}`, { method: 'DELETE' }),
  banNode: (id: number, reason?: string | null) =>
    request<void>(`/nodes/${id}/ban`, { method: 'POST', ...jsonBody({ reason }) }),
  unbanNode: (id: number) => request<void>(`/nodes/${id}/unban`, { method: 'POST' }),
  forceOfflineNode: (id: number, reason?: string | null) =>
    request<void>(`/nodes/${id}/force-offline`, { method: 'POST', ...jsonBody({ reason }) }),
  restoreOnlineNode: (id: number) => request<void>(`/nodes/${id}/restore-online`, { method: 'POST' }),
  bindNode: (node_id: number, license_id: number) =>
    request<string>('/node-bindings', { method: 'POST', ...jsonBody({ node_id, license_id }) }),
  unbindNode: (node_id: number, license_id: number) =>
    request<void>('/node-bindings', { method: 'DELETE', ...jsonBody({ node_id, license_id }) }),
  cleanUnboundNodes: () => request<{ deleted: number }>('/node-cleanups/unbound', { method: 'DELETE' }),

  listControlServices: (query: { product_id?: number; page?: number; page_size?: number }) =>
    request<ControlServiceData[]>(withQuery('/control-services', query)),
  createControlService: (data: {
    product_id?: number | null;
    identifier: string;
    name: string;
    description?: string | null;
    service_type: string;
    input_schema: unknown;
    output_schema: unknown;
  }) => request<ControlServiceData>('/control-services', { method: 'POST', ...jsonBody(data) }),
  getControlService: (id: number) => request<ControlServiceData>(`/control-services/${id}`),
  updateControlService: (id: number, data: Partial<Omit<ControlServiceData, 'id' | 'identifier' | 'status'>>) =>
    request<ControlServiceData>(`/control-services/${id}`, { method: 'PATCH', ...jsonBody(data) }),
  updateControlServiceStatus: (id: number, status: number) =>
    request<ControlServiceData>(`/control-services/${id}/status`, { method: 'POST', ...jsonBody({ status }) }),
  deleteControlService: (id: number) => request<void>(`/control-services/${id}`, { method: 'DELETE' }),

  listNodeCapabilities: (query: { node_id?: number; page?: number; page_size?: number }) =>
    request<NodeCapabilityData[]>(withQuery('/node-capabilities', query)),
  reportNodeCapability: (data: { node_id: number; service_identifier: string; schema: unknown; protocol: string; endpoint?: string | null }, nodeToken: string) =>
    request<NodeCapabilityData>('/node-capabilities', { method: 'POST', ...jsonBody(data) }, { role: 'node', token: nodeToken }),

  createControlCommand: (data: { node_id: number; service_identifier: string; payload: unknown }) =>
    request<ControlCommandData>('/control-commands', { method: 'POST', ...jsonBody(data) }),
  listControlCommands: (query: { node_id?: number; service_identifier?: string; status?: number; page?: number; page_size?: number }) =>
    request<ControlCommandData[]>(withQuery('/control-commands', query)),
  getControlCommand: (id: number) => request<ControlCommandData>(`/control-commands/${id}`),
  completeControlCommand: (id: number, data: { status: string; result?: unknown; error_message?: string | null }, nodeToken: string) =>
    request<ControlCommandData>(`/control-commands/${id}/complete`, { method: 'POST', ...jsonBody(data) }, { role: 'node', token: nodeToken }),

  registerAccess: (data: { device_code: string; license_key: string; product_id: number; version_code: string }) =>
    request<RegisterResult>('/access/register', { method: 'POST', ...jsonBody(data) }, { role: 'public' }),
  heartbeat: (data: { device_code: string; license_key: string; product_id: number; version_code: string }) =>
    request<HeartbeatResult>('/access/heartbeat', { method: 'POST', ...jsonBody(data) }, { role: 'public' }),
};
