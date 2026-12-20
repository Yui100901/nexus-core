export interface ApiResponse<T> {
  code: number;
  message: string;
  data?: T;
}

export type ProductStatus = 1 | 2 | 3;

export interface ProductData {
  id: number;
  name: string;
  description?: string | null;
  status: ProductStatus;
  min_supported_version_id?: number | null;
  versions?: ProductVersionData[];
}

export interface AccessProfile {
  product_id: number;
  app_key: string;
  signing_key: string;
  encryption_key: string;
}

export type AccessSecurity = { enabled: false } | { enabled: true; profile: AccessProfile };

export interface DeviceGrant {
  grant: string;
  expires_at: string;
}

export type ReleasePlan =
  | { release_method: 1; release_date: string }
  | { release_method: 0 | 2; release_date?: never };

export interface ProductVersionData {
  id: number;
  product_id: number;
  version_code: string;
  release_date?: string | null;
  description?: string | null;
  status: number;
}

export interface LicenseData {
  id: number;
  product_id: number;
  license_key_hint: string;
  validity_hours: number;
  activated_at: string | null;
  expired_at: string | null;
  current_node_count: number;
  status: number;
  remark?: string | null;
  max_nodes: number;
  max_concurrent: number;
  feature_mask: string;
}

export type LicenseIssue = Pick<LicenseData, 'product_id' | 'validity_hours' | 'max_nodes' | 'max_concurrent'>
  & Partial<Pick<LicenseData, 'feature_mask' | 'remark'>>;

export type LicensePatch = Partial<Pick<LicenseData, 'max_nodes' | 'max_concurrent' | 'feature_mask' | 'remark'>>;

export interface IssuedLicenseData extends LicenseData {
  license_key: string;
}

export interface LicenseCleanupOptions {
  product_id?: number;
  all_products: boolean;
  include_revoked: boolean;
  cutoff: string;
}

export interface LicenseCleanupPreview extends LicenseCleanupOptions {
  preview_id: string;
  expires_at: string;
  expired: number;
  revoked: number;
  deferred: number;
}

export interface ArchivedLicense extends Pick<LicenseData, 'id' | 'product_id' | 'license_key_hint' | 'status'> {
  archived_at: string;
}

export interface NodeData {
  id: number;
  device_code: string;
  status: number;
  metadata?: string | null;
}

export interface OnlineSummary {
  total_online: number;
  nodes: Array<{
    product_id: number;
    device_code: string;
    node_id: number;
    license_id: number;
  }>;
  by_product: Array<{ key: string; count: number }>;
  by_license: Array<{ key: string; count: number }>;
}

export interface NodeHeartbeat {
  id: number;
  device_code: string;
  status: number;
  last_seen_at?: string | null;
  online_at?: string | null;
  offline_at?: string | null;
}

export interface AuditLog {
  id: number;
  resource_type: string;
  resource_id: number;
  action: string;
  operator: string;
  data: unknown;
  created_at?: string;
}

export interface ControlServiceData {
  id: number;
  product_id?: number | null;
  identifier: string;
  name: string;
  description?: string | null;
  service_type: string;
  input_schema: unknown;
  output_schema: unknown;
  status: number;
}

export interface ServiceScopeSelection {
  mode: 'all' | 'allowlist' | 'none';
  service_identifiers: string[];
}

export interface LicenseServiceScopeData extends ServiceScopeSelection {
  license_id: number;
  product_id: number;
  legacy: boolean;
  services: Array<Pick<ControlServiceData, 'identifier' | 'name' | 'product_id' | 'status'> & { allowed: boolean }>;
}

export interface NodeCapabilityData {
  id: number;
  node_id: number;
  service_identifier: string;
  schema: unknown;
  protocol: string;
  endpoint?: string | null;
  status: number;
}

export interface ControlCommandData {
  receipt_pending?: boolean;
  id: number;
  node_id: number;
  service_identifier: string;
  payload: unknown;
  converted_payload: unknown;
  status: number;
  result: unknown;
  error_message?: string | null;
}

export interface RegisterResult {
  node_token?: string;
  node_id: number;
  license_id: number;
  product_id: number;
  license_key_hint: string;
  license_status: number;
  feature_mask: string;
  entitlement_version: number;
  expired_at: string | null;
  max_nodes: number;
  current_node_count: number;
  max_concurrent: number;
  heartbeat_interval: number;
  binding_established: boolean;
}

export interface HeartbeatResult extends Pick<RegisterResult,
  'node_id' | 'product_id' | 'license_id' | 'feature_mask' | 'entitlement_version' | 'expired_at'> {
  online: boolean;
  pending_control?: {
    count: number;
    command_ids: number[];
  };
  [key: string]: unknown;
}
