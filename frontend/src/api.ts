export interface GateCheck { id: string; name: string; pass: boolean; detail: string }
export interface GateResult { checks: GateCheck[]; warnings: string[]; pass_all: boolean }
export interface Slots {
  service: string; version: string; target: string; mode: string;
  features: string[]; ports: number[]; arch: string; os: string; workers: number;
  upstream: string; cred_ref: string; derived: string[];
  artifact_source?: string; ssh_user?: string; ssh_port?: number;
  cluster_mode?: string; nodes?: string[]; roles?: Record<string, string>; params?: Record<string, string>
}
export interface ArtifactPlan {
  source: string; reason: string; package?: string; sha256?: string; repo_base?: string
}
export interface PlanView {
  id: number; workspace_id: number; prompt: string; env: string; role: string; stage: string;
  slots: Slots; questions: string[]; blocked: string[]; source: string;
  files: Record<string, string>; gate: GateResult;
  artifact_plan?: ArtifactPlan; repo_base_url?: string;
  reviewed: boolean; dry_run: boolean; allow_cleanup: boolean; task_id: string; created_at: string
}
export interface SSHCred {
  target?: string; port: number; user: string;
  password?: string; private_key?: string
}
export interface TaskView {
  task_id: string; plan_id: number; target: string; env: string; status: string;
  exit_code: number; probe_ok: boolean; error_text: string; diagnosis: string;
  logs: string[]; created_at: string
}
export interface NodeDef {
  ip: string; group?: string; role?: string; vars?: Record<string, string>
}
export interface ParamField {
  key: string; label: string; default: string; hint?: string; required?: boolean
}
export interface TemplateView {
  id: number; name: string; service: string; architecture: string; description: string;
  source: string; params: ParamField[]; nodes: NodeDef[]; files: Record<string, string>;
  created_at: string; updated_at: string
}
export interface WorkspaceRow {
  id: number; name: string; service: string; architecture: string; description: string;
  template_id: number; latest_plan_id: number; created_at: string; updated_at: string
}
export interface InstalledPkg { name: string; version: string; managed_by?: string }
export interface HostEnv {
  ip: string; reachable: boolean; facts_parsed?: boolean; error?: string;
  os_family?: string; os?: string; os_version?: string; kernel?: string; arch?: string;
  python_version?: string; pkg_mgr?: string; service_mgr?: string; selinux?: string; firewall?: string;
  ipv4?: string[]; default_ip?: string; service_installed?: InstalledPkg[];
  yum_repos?: string[]; repo_ok: boolean; repo_error?: string; ipv4_only: boolean;
  platform_repo_ok: boolean; outbound_ok: boolean; listening_ports?: string[];
  disk_free?: string; mem_total?: string; warnings?: string[]
}
export interface EnvSnapshot {
  collected_at: string; service?: string; repo_base_url?: string; hosts: HostEnv[]
}
export interface WorkspaceView extends WorkspaceRow {
  template?: TemplateView; nodes: NodeDef[]; params: Record<string, string>;
  env?: EnvSnapshot;
  messages: { id: number; role: string; text: string }[];
  latest_plan?: PlanView; last_task?: TaskView
}
export interface ChatResult {
  plan?: PlanView; reply: string; llm_enabled: boolean; source: string
}
export interface WorkspaceAnalysis {
  workspace_id: number; llm_enabled: boolean; source: string; summary: string;
  cause: string; suggestions: string[]; patches?: Record<string, string>;
  params?: Record<string, string>; rule_diagnosis: string; notice?: string; task_id?: string
}
export interface LLMConfig {
  base_url: string; api_key?: string; has_api_key?: boolean;
  model: string; diag_model: string; mode: string; updated_at?: string
}
export interface ServiceRow {
  id: number; instance_id: string; name: string; version: string; target: string;
  mode: string; arch: string; os: string; install_path: string; config_path: string;
  log_path: string; ports: string; status: string; config_ver: number;
  config_text?: string; bundle_id: string;
  start_cmd: string; stop_cmd: string; restart_cmd: string; status_cmd: string;
  config_files: string; task_id: string; workspace_id: number;
  last_action: string; last_action_at?: string; last_action_by: string;
  last_action_output?: string
}
export interface ServiceActionResult {
  instance_id: string; action: string; command: string; exit_code: number;
  status: string; output: string; logs: string[]
}
export interface ServiceCommandsRequest {
  start_cmd: string; stop_cmd: string; restart_cmd: string; status_cmd: string;
  config_files: string; config_path: string
}
export interface ImportServiceRequest {
  workspace_id: number; target: string; name: string; version: string;
  mode: string; arch: string; os: string; ports: string; status: string; task_id: string
}
export interface BundleRow {
  id: number; bundle_id: string; name: string; version: string; mode: string;
  adapt_info: string; sha256: string; task_id: string; files?: Record<string, string>
}
export interface ArtifactRow {
  id: number; name: string; version: string; arch: string; os: string;
  kind: string; format: string; path: string; file_size: number;
  sha256: string; source: string; upload_mode: string; verified_at: string;
  url: string; download_cmd: string; install_cmd: string
}
export interface PackageMeta {
  name?: string; version?: string; arch?: string; os?: string; format?: string
}

export async function uploadArtifact(form: FormData): Promise<ArtifactRow> {
  const resp = await fetch('/api/v1/repo/upload', {
    method: 'POST',
    headers: { 'X-OPDeploy-Role': currentRole, 'X-OPDeploy-Env': currentEnv },
    body: form,
  })
  const data = await resp.json().catch(() => ({}))
  if (!resp.ok) throw new Error((data as { error?: string }).error || `HTTP ${resp.status}`)
  return data as ArtifactRow
}
export interface HostRow {
  id: number; ip: string; name: string; arch: string; cpu: number; mem_gb: number;
  disk_gb: number; nic_mbps: number; os: string; source: string; cred_ref: string
}
export interface AuditRow {
  id: number; action: string; target: string; role: string; env: string;
  result: string; detail: string; created_at: string
}

let currentRole = 'engineer'
let currentEnv = 'staging'
export function setContext(role: string, env: string) {
  currentRole = role
  currentEnv = env
}

export async function api<T>(path: string, method = 'GET', body?: unknown): Promise<T> {
  const resp = await fetch('/api/v1' + path, {
    method,
    headers: {
      'Content-Type': 'application/json',
      'X-OPDeploy-Role': currentRole,
      'X-OPDeploy-Env': currentEnv,
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const data = await resp.json().catch(() => ({}))
  if (!resp.ok) throw new Error((data as { error?: string }).error || `HTTP ${resp.status}`)
  return data as T
}
