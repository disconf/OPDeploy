<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  api, uploadArtifact, setContext, type PlanView, type TaskView, type ServiceRow,
  type BundleRow, type ArtifactRow, type PackageMeta, type HostRow, type AuditRow, type SSHCred,
  type TemplateView, type WorkspaceRow, type WorkspaceView, type ChatResult,
  type WorkspaceAnalysis, type LLMConfig, type NodeDef, type ParamField,
  type EnvSnapshot, type HostEnv, type ServiceActionResult, type ServiceCommandsRequest,
  type ImportServiceRequest,
} from './api'

const NAV = [
  { id: 'chat', label: '对话实施台' },
  { id: 'templates', label: '自定义模板' },
  { id: 'services', label: '应用服务列表' },
  { id: 'bundles', label: '应用部署包' },
  { id: 'repo', label: '软件仓库' },
  { id: 'hosts', label: '资源池' },
  { id: 'settings', label: '平台设置' },
]
const page = ref('chat')
const env = ref('staging')
const role = ref('engineer')
const busy = ref(false)

// 工作区
const workspaces = ref<WorkspaceRow[]>([])
const currentWS = ref<WorkspaceView | null>(null)
const wsForm = reactive({ name: '', service: '', architecture: 'standalone', description: '', template_id: 0 })
const showNewWS = ref(false)
const wsParamsText = ref('')
const nodesText = ref('')
const showNodes = ref(false)
const showProbe = ref(false)
const probing = ref(false)
const envSnapshot = ref<EnvSnapshot | null>(null)

// 对话与产物
const prompt = ref('')
const allowCleanup = ref(false)
const messages = ref<{ role: 'user' | 'agent'; text: string }[]>([])
const plan = ref<PlanView | null>(null)
const activeFile = ref('playbook.yml')
const reviewed = ref(false)
const confirmProd = ref(false)
const task = ref<TaskView | null>(null)
const showTask = ref(false)
const deploying = ref(false)
const showParams = ref(true)
const editMode = ref(false)
const fileDraft = ref('')
const params = ref({ target: '', version: '', arch: 'x86_64', artifact_source: 'auto', ssh_user: 'root', ssh_port: 22 })
const cred = ref({ auth: 'password', user: 'root', port: 22, password: '', private_key: '' })
const analysis = ref<WorkspaceAnalysis | null>(null)
const analysisQuestion = ref('')

// 自定义模板库
const templates = ref<TemplateView[]>([])
const showTplEdit = ref(false)
const tplEdit = reactive<{ id: number; name: string; service: string; architecture: string; description: string; source: string; paramsText: string; nodesText: string; files: Record<string, string> }>({
  id: 0, name: '', service: '', architecture: 'standalone', description: '', source: 'manual',
  paramsText: '[]', nodesText: '[]', files: {},
})
const tplActiveFile = ref('playbook.yml')
const tplNewFile = ref('')

// 平台设置
const llmCfg = reactive<LLMConfig>({ base_url: '', api_key: '', has_api_key: false, model: 'deepseek-chat', diag_model: '', mode: 'single' })
const llmClearKey = ref(false)

const fileNames = computed(() => Object.keys(plan.value?.files || {}))
const currentFile = computed(() => plan.value?.files?.[activeFile.value] || '')
const tplFileNames = computed(() => Object.keys(tplEdit.files || {}))
const llmEnabled = computed(() => Boolean(llmCfg.base_url))

function syncCtx() { setContext(role.value, env.value) }
function err(e: unknown) { ElMessage.error(e instanceof Error ? e.message : String(e)) }

function nodesToText(nodes: NodeDef[]): string {
  return (nodes || []).map(n => {
    const vars = n.vars ? Object.entries(n.vars).map(([k, v]) => `${k}=${v}`).join(';') : ''
    return [n.ip, n.group || 'target', n.role || 'node', vars].filter(Boolean).join(' | ')
  }).join('\n')
}
function parseNodesText(text: string): NodeDef[] {
  return text.split('\n').map(s => s.trim()).filter(Boolean).map(line => {
    const [ip, group, roleName, varsPart] = line.split('|').map(s => (s || '').trim())
    const vars: Record<string, string> = {}
    if (varsPart) for (const kv of varsPart.split(';')) {
      const [k, ...rest] = kv.split('=')
      if (k?.trim()) vars[k.trim()] = rest.join('=').trim()
    }
    return { ip, group: group || 'target', role: roleName || 'node', vars }
  }).filter(n => n.ip)
}
function paramsToText(p: Record<string, string>): string {
  return Object.entries(p || {}).map(([k, v]) => `${k}=${v}`).join('\n')
}
function parseParamsText(text: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const line of text.split('\n').map(s => s.trim()).filter(Boolean)) {
    const [k, ...rest] = line.split('=')
    if (k?.trim()) out[k.trim()] = rest.join('=').trim()
  }
  return out
}

async function loadWorkspaces() {
  try {
    workspaces.value = await api<WorkspaceRow[]>('/workspaces')
    if (!currentWS.value && workspaces.value.length) await selectWorkspace(workspaces.value[0].id)
  } catch (e) { err(e) }
}
async function loadTemplates() {
  try { templates.value = await api<TemplateView[]>('/templates') } catch (e) { err(e) }
}
async function loadLLM() {
  try {
    const c = await api<LLMConfig>('/llm/config')
    Object.assign(llmCfg, c)
    llmCfg.api_key = ''
  } catch (e) { err(e) }
}
async function selectWorkspace(id: number) {
  try {
    const w = await api<WorkspaceView>(`/workspaces/${id}`)
    currentWS.value = w
    messages.value = (w.messages || []).map(m => ({ role: m.role as 'user' | 'agent', text: m.text }))
    if (!messages.value.length) {
      messages.value.push({ role: 'agent', text: `已进入「${w.name}」工作区（服务：${w.service}，架构：${w.architecture}）。\n所有对话、产物修正、报错分析与执行均只针对本工作区；不手动删除不会消失。\n\n直接描述需求让 AI 生成 playbook，或在左侧手工编辑产物 / 绑定自定义模板。` })
    }
    plan.value = w.latest_plan || null
    task.value = w.last_task || null
    showTask.value = false
    analysis.value = null
    reviewed.value = !!w.latest_plan?.reviewed
    activeFile.value = 'playbook.yml'
    editMode.value = false
    nodesText.value = nodesToText(w.nodes || [])
    wsParamsText.value = paramsToText(w.params || {})
    envSnapshot.value = w.env || null
    syncParamsFromPlan(w.latest_plan || null)
  } catch (e) { err(e) }
}
function syncParamsFromPlan(p: PlanView | null) {
  params.value = {
    target: p?.slots?.target || currentWS.value?.nodes?.[0]?.ip || '',
    version: p?.slots?.version || '',
    arch: p?.slots?.arch || 'x86_64',
    artifact_source: p?.slots?.artifact_source || 'auto',
    ssh_user: p?.slots?.ssh_user || 'root',
    ssh_port: p?.slots?.ssh_port || 22,
  }
  cred.value.user = params.value.ssh_user
  cred.value.port = params.value.ssh_port
  if (p?.slots?.params && Object.keys(p.slots.params).length && !wsParamsText.value) {
    wsParamsText.value = paramsToText(p.slots.params)
  }
}
async function createWorkspace() {
  syncCtx()
  if (!wsForm.name.trim()) { ElMessage.warning('请填写工作区名称'); return }
  try {
    await api('/workspaces', 'POST', { ...wsForm })
    showNewWS.value = false
    wsForm.name = ''; wsForm.service = ''; wsForm.description = ''; wsForm.template_id = 0
    await loadWorkspaces()
    const found = workspaces.value.find(w => w.name === currentWS.value?.name)
    if (found) await selectWorkspace(found.id)
    ElMessage.success('工作区已创建')
  } catch (e) { err(e) }
}
async function deleteWorkspace() {
  if (!currentWS.value) return
  try {
    const { value } = await ElMessageBox.prompt('删除后不可恢复，请填写删除原因（审计留痕）', `确认删除工作区「${currentWS.value.name}」`, {
      confirmButtonText: '确认删除', cancelButtonText: '取消', inputPlaceholder: '例如：实施已完成',
    })
    await api(`/workspaces/${currentWS.value.id}?confirm=true`, 'DELETE', { confirm: true, reason: value })
    currentWS.value = null
    messages.value = []
    plan.value = null
    await loadWorkspaces()
    ElMessage.success('工作区已手动删除（历史执行记录保留备查）')
  } catch (e) { if (e !== 'cancel' && e !== 'close') err(e) }
}
async function saveWorkspaceMeta() {
  if (!currentWS.value) return
  try {
    const w = await api<WorkspaceView>(`/workspaces/${currentWS.value.id}`, 'PUT', {
      name: currentWS.value.name, service: currentWS.value.service,
      architecture: currentWS.value.architecture, description: currentWS.value.description,
      template_id: currentWS.value.template_id,
      nodes: parseNodesText(nodesText.value), params: parseParamsText(wsParamsText.value),
    })
    currentWS.value = w
    showNodes.value = false
    ElMessage.success('工作区节点、参数与模板绑定已保存')
  } catch (e) { err(e) }
}
async function bindTemplate() {
  if (!currentWS.value) return
  await saveWorkspaceMeta()
  const p = await api<PlanView>('/plan', 'POST', { prompt: `按模板 ${currentWS.value.template_id} 渲染产物`, workspace_id: currentWS.value.id })
  plan.value = p
  reviewed.value = false
  syncParamsFromPlan(p)
  messages.value.push({ role: 'agent', text: `已按绑定模板渲染 ${Object.keys(p.files).length} 份产物，门禁=${p.gate.pass_all}。可继续在左侧改参数或文件。` })
}

function envSummary(h: HostEnv): string {
  if (!h.facts_parsed) return `${h.ip} · 可达，但环境事实未解析（不采信任何源/网络结论）`
  const os = [h.os, h.os_version].filter(Boolean).join(' ')
  return `${h.ip} · ${h.reachable ? '可达' : '不可达'} · ${os || '未知系统'} · ${h.arch || '?'} · ${h.pkg_mgr || '?'} · Python ${h.python_version || '?'}${h.repo_ok ? '' : ' · 系统源异常'}`
}
async function collectEnv() {
  if (!currentWS.value) { ElMessage.warning('请先选择工作区'); return }
  syncCtx()
  probing.value = true
  const ssh: SSHCred = {
    target: params.value.target || currentWS.value.nodes?.[0]?.ip,
    port: Number(cred.value.port) || 22, user: cred.value.user || 'root',
    password: cred.value.auth === 'password' ? cred.value.password : undefined,
    private_key: cred.value.auth === 'key' ? cred.value.private_key : undefined,
  }
  try {
    const snap = await api<EnvSnapshot>(`/workspaces/${currentWS.value.id}/probe`, 'POST', { ssh })
    envSnapshot.value = snap
    showProbe.value = true
    const ok = (snap.hosts || []).filter(h => h.reachable).length
    const parsed = (snap.hosts || []).filter(h => h.reachable && h.facts_parsed).length
    const lines = (snap.hosts || []).map(h => `${h.ip}: ${h.reachable ? envSummary(h) : '不可达 - ' + (h.error || '')}`)
    const note = parsed > 0
      ? '后续 AI 生成/修正 playbook 将严格依据这些真实环境事实（OS、包管理器、架构、可用源、实际 IPv4、已装版本、端口占用），不再盲猜。'
      : '注意：本次虽连通目标机，但环境事实未能解析，AI 仍不知道目标机真实环境；请重新采集环境或检查控制端 ansible stdout callback 插件。'
    messages.value.push({ role: 'agent', text: `已完成只读环境采集（${ok}/${snap.hosts.length} 台可达，${parsed} 台事实解析成功）：\n${lines.join('\n')}\n\n${note}` })
    ElMessage[parsed > 0 ? 'success' : 'warning'](parsed > 0 ? `环境采集完成：${parsed} 台事实解析成功` : (ok > 0 ? '已连通但环境事实未解析，请重新采集' : '环境采集失败：请检查 SSH 账号密码/网络'))
    // 若采集到的 IP 与参数不一致，自动对齐主目标 IP
    const first = (snap.hosts || []).find(h => h.reachable)
    if (first && !params.value.target) params.value.target = first.ip
  } catch (e) { err(e) } finally {
    cred.value.password = ''; cred.value.private_key = ''; probing.value = false
  }
}

async function sendPrompt(text?: string) {
  if (!currentWS.value) { ElMessage.warning('请先新建或选择工作区'); return }
  const q = (text ?? prompt.value).trim()
  if (!q) return
  syncCtx()
  prompt.value = ''
  messages.value.push({ role: 'user', text: q })
  busy.value = true
  try {
    const res = await api<ChatResult>(`/workspaces/${currentWS.value.id}/chat`, 'POST', {
      prompt: q, allow_cleanup: allowCleanup.value,
    })
    messages.value.push({ role: 'agent', text: res.reply })
    if (res.plan) {
      plan.value = res.plan
      allowCleanup.value = !!res.plan.allow_cleanup
      reviewed.value = !!res.plan.reviewed
      task.value = null
      activeFile.value = 'playbook.yml'
      syncParamsFromPlan(res.plan)
    }
  } catch (e) {
    messages.value.push({ role: 'agent', text: '请求失败：' + (e instanceof Error ? e.message : String(e)) })
    err(e)
  } finally { busy.value = false }
}

async function analyzeError() {
  if (!currentWS.value) return
  syncCtx()
  busy.value = true
  try {
    analysis.value = await api<WorkspaceAnalysis>(`/workspaces/${currentWS.value.id}/analyze`, 'POST', { question: analysisQuestion.value })
    messages.value.push({ role: 'agent', text: analysis.value.summary + (analysis.value.notice ? '\n\n' + analysis.value.notice : '') })
    analysisQuestion.value = ''
  } catch (e) { err(e) } finally { busy.value = false }
}
async function applyAnalysis() {
  if (!currentWS.value || !analysis.value?.patches) return
  syncCtx()
  try {
    const p = await api<PlanView>(`/workspaces/${currentWS.value.id}/apply-patch`, 'POST', {
      patches: analysis.value.patches, params: analysis.value.params || {},
    })
    plan.value = p
    reviewed.value = false
    editMode.value = false
    messages.value.push({ role: 'agent', text: `已应用 AI 修正补丁并重新运行 6 门禁（${p.gate.pass_all ? '通过' : '未通过'}），请核对后重新执行部署。` })
    ElMessage[p.gate.pass_all ? 'success' : 'warning']('修正已应用')
  } catch (e) { err(e) }
}

async function applyParams() {
  if (!plan.value) return
  syncCtx()
  busy.value = true
  try {
    const slots = {
      ...plan.value.slots,
      target: params.value.target, version: params.value.version, arch: params.value.arch,
      artifact_source: params.value.artifact_source,
      ssh_user: cred.value.user || params.value.ssh_user, ssh_port: Number(cred.value.port) || 22,
      params: parseParamsText(wsParamsText.value),
    }
    if (currentWS.value) {
      await api(`/workspaces/${currentWS.value.id}`, 'PUT', {
        name: currentWS.value.name, service: currentWS.value.service,
        architecture: currentWS.value.architecture, description: currentWS.value.description,
        template_id: currentWS.value.template_id,
        nodes: parseNodesText(nodesText.value), params: slots.params,
      })
    }
    const p = await api<PlanView>(`/plan/${plan.value.id}/update`, 'POST', { slots })
    plan.value = p
    reviewed.value = false
    syncParamsFromPlan(p)
    messages.value.push({ role: 'agent', text: `已应用人工参数并重跑 6 门禁（${p.gate.pass_all ? '通过' : '未通过'}）。` })
    ElMessage[p.gate.pass_all ? 'success' : 'warning']('参数已应用')
  } catch (e) { err(e) } finally { busy.value = false }
}
async function saveFileEdit() {
  if (!plan.value) return
  syncCtx()
  try {
    const p = await api<PlanView>(`/plan/${plan.value.id}/update`, 'POST', { files: { [activeFile.value]: fileDraft.value } })
    plan.value = p
    reviewed.value = false
    syncParamsFromPlan(p)
    ElMessage[p.gate.pass_all ? 'success' : 'warning']('文件修改已保存并重跑 6 门禁')
  } catch (e) { err(e) }
}
function toggleEdit() { editMode.value = !editMode.value; fileDraft.value = currentFile.value }
async function doReview() {
  if (!plan.value) return
  syncCtx()
  try { plan.value = await api<PlanView>(`/plan/${plan.value.id}/review`, 'POST'); ElMessage.success('人工核对完成') }
  catch (e) { err(e) }
}
async function doDryRun() {
  if (!plan.value) return
  try {
    plan.value = await api<PlanView>(`/plan/${plan.value.id}/dryrun`, 'POST')
    reviewed.value = false
    ElMessage[plan.value.gate.pass_all ? 'success' : 'warning'](plan.value.gate.pass_all ? '干跑通过' : '干跑未通过')
  } catch (e) { err(e) }
}
async function doDeploy() {
  if (!plan.value || deploying.value) return
  syncCtx()
  busy.value = true
  const ssh: SSHCred = {
    target: params.value.target, port: Number(cred.value.port) || 22, user: cred.value.user || 'root',
    password: cred.value.auth === 'password' ? cred.value.password : undefined,
    private_key: cred.value.auth === 'key' ? cred.value.private_key : undefined,
  }
  try {
    // 异步提交：HTTP 立即返回，Ansible 在平台后台独立上下文执行，
    // 关闭页面 / 网络断开 / 网关超时都不会再杀掉远程任务。
    const ack = await api<{ task_id: string; status: string; poll_url: string }>('/deploy/async', 'POST', {
      plan_id: plan.value.id, role: role.value, env: env.value, confirm_prod: confirmProd.value, ssh,
    })
    task.value = {
      task_id: ack.task_id, plan_id: plan.value.id, target: params.value.target,
      env: env.value, status: 'RUNNING', exit_code: 0, probe_ok: false,
      error_text: '', diagnosis: '', logs: ['部署已提交后台执行，正在连接目标机…'],
      created_at: new Date().toISOString(),
    }
    showTask.value = true
    deploying.value = true
    messages.value.push({ role: 'agent', text: `部署任务 ${ack.task_id} 已在后台独立执行；页面关闭或网络断开不会中断远程任务，下方日志实时刷新。` })
    void pollDeploy(ack.task_id)
  } catch (e) { err(e) } finally {
    cred.value.password = ''; cred.value.private_key = ''; busy.value = false
  }
}

async function pollDeploy(taskID: string) {
  const deadline = Date.now() + 30 * 60 * 1000
  try {
    while (deploying.value && Date.now() < deadline) {
      await new Promise(r => setTimeout(r, 1000))
      const tv = await api<TaskView>(`/tasks/${taskID}/logs`)
      task.value = tv
      if (tv.status !== 'RUNNING') {
        deploying.value = false
        messages.value.push({ role: 'agent', text: tv.status === 'SUCCESS'
          ? `部署成功（Ansible rc=0 且探针通过）。已写入应用服务列表并自动打包。任务 ${tv.task_id}`
          : `部署失败：${tv.error_text || '探针未通过'}\n规则诊断：${tv.diagnosis}\n点「让 AI 分析报错」可获取针对性修正补丁。` })
        if (tv.status === 'SUCCESS') {
          await new Promise(r => setTimeout(r, 600))
          await loadAll()
        }
        return
      }
    }
    if (deploying.value) {
      deploying.value = false
      messages.value.push({ role: 'agent', text: `任务 ${taskID} 轮询超时，后台仍在执行；可点「任务日志 / 诊断」继续查看。` })
    }
  } catch (e) { deploying.value = false; err(e) }
}

async function cancelDeploy() {
  if (!task.value?.task_id) return
  try {
    await api(`/tasks/${task.value.task_id}/cancel`, 'POST', {})
    ElMessage.warning('已请求取消后台部署，正在等待 Ansible 收敛')
  } catch (e) { err(e) }
}
async function saveAsTemplate() {
  if (!currentWS.value) return
  try {
    const { value } = await ElMessageBox.prompt('新模板名称', '将当前工作区产物沉淀为自定义模板', { inputPlaceholder: '例如：Kafka 3.7 三节点 KRaft' })
    await api(`/workspaces/${currentWS.value.id}/save-as-template`, 'POST', { name: value, description: currentWS.value.description })
    await loadTemplates()
    ElMessage.success('已保存为自定义模板，可复用与继续编辑')
  } catch (e) { if (e !== 'cancel' && e !== 'close') err(e) }
}
function copyCurrent() { navigator.clipboard?.writeText(currentFile.value); ElMessage.success('已复制') }
function downloadCurrent() {
  const blob = new Blob([currentFile.value], { type: 'text/plain;charset=utf-8' })
  const a = document.createElement('a'); a.href = URL.createObjectURL(blob)
  a.download = activeFile.value.split('/').pop() || 'artifact.txt'; a.click(); URL.revokeObjectURL(a.href)
}

// 自定义模板编辑器
const MINIMAL_PLAYBOOK = `---
- name: 自定义服务部署
  hosts: all
  become: true
  tasks:
    - name: 架构采集
      command: uname -m
      register: host_arch
      changed_when: false
    - name: 架构断言
      assert:
        that: host_arch.stdout == 'x86_64'
        fail_msg: "架构不匹配"
    - name: 依赖安装
      yum:
        name: ["curl", "ca-certificates"]
        state: present
    - name: 存活性检查
      uri:
        url: "http://127.0.0.1:{{ tpl.http_port }}/health"
        status_code: 200
      register: probe
      retries: 5
      delay: 2
      until: probe.status == 200
  handlers:
    - name: reload service
      systemd:
        name: demo
        state: restarted
`
function openTplNew() {
  Object.assign(tplEdit, {
    id: 0, name: '', service: '', architecture: 'standalone', description: '', source: 'manual',
    paramsText: JSON.stringify([{ key: 'http_port', label: 'HTTP 端口', default: '8080', required: true }], null, 2),
    nodesText: '[]',
    files: { 'playbook.yml': MINIMAL_PLAYBOOK, 'roles/demo/defaults/main.yml': 'http_port: "{{ tpl.http_port }}"\n' },
  })
  tplActiveFile.value = 'playbook.yml'
  showTplEdit.value = true
}
function openTplEdit(t: TemplateView) {
  Object.assign(tplEdit, {
    id: t.id, name: t.name, service: t.service, architecture: t.architecture,
    description: t.description, source: t.source,
    paramsText: JSON.stringify(t.params || [], null, 2),
    nodesText: JSON.stringify(t.nodes || [], null, 2),
    files: JSON.parse(JSON.stringify(t.files || {})),
  })
  tplActiveFile.value = 'playbook.yml'
  showTplEdit.value = true
}
async function saveTpl() {
  syncCtx()
  try {
    const body = {
      name: tplEdit.name, service: tplEdit.service, architecture: tplEdit.architecture,
      description: tplEdit.description, source: tplEdit.source,
      params: JSON.parse(tplEdit.paramsText || '[]') as ParamField[],
      nodes: JSON.parse(tplEdit.nodesText || '[]') as NodeDef[],
      files: tplEdit.files,
    }
    if (tplEdit.id) await api(`/templates/${tplEdit.id}`, 'PUT', body)
    else await api('/templates', 'POST', body)
    showTplEdit.value = false
    await loadTemplates()
    ElMessage.success('自定义模板已保存')
  } catch (e) { err(e) }
}
function addTplFile() {
  const name = tplNewFile.value.trim()
  if (!name || name.includes('..') || name === 'inventory') { ElMessage.warning('文件名不合法'); return }
  tplEdit.files[name] = ''
  tplActiveFile.value = name
  tplNewFile.value = ''
}
function removeTplFile(name: string) {
  if (name === 'playbook.yml') { ElMessage.warning('playbook.yml 不可删除'); return }
  delete tplEdit.files[name]
  tplActiveFile.value = 'playbook.yml'
}
async function deleteTpl(t: TemplateView) {
  try {
    await ElMessageBox.confirm(`确认删除自定义模板「${t.name}」？已创建的工作区不受影响。`, '删除模板', { type: 'warning' })
    await api(`/templates/${t.id}?confirm=true`, 'DELETE')
    await loadTemplates()
    ElMessage.success('模板已删除')
  } catch (e) { if (e !== 'cancel' && e !== 'close') err(e) }
}
async function importStarter() {
  try {
    await api('/templates/import-starter', 'POST', {})
    await loadTemplates()
    ElMessage.success('已导入 nginx 示例模板（可自由编辑或删除）')
  } catch (e) { err(e) }
}

// 平台设置：大模型在线配置
async function saveLLM() {
  syncCtx()
  try {
    const body = { ...llmCfg, clear_key: llmClearKey.value }
    const res = await api<LLMConfig>('/llm/config', 'POST', body)
    Object.assign(llmCfg, res)
    llmCfg.api_key = ''
    llmClearKey.value = false
    ElMessage.success('大模型配置已保存并即时生效')
  } catch (e) { err(e) }
}
async function testLLM() {
  try {
    const r = await api<{ ok: boolean; reply: string }>('/llm/test', 'POST', {})
    ElMessage.success(`连通成功：${r.reply}`)
  } catch (e) { err(e) }
}

// 其余页面数据
const services = ref<ServiceRow[]>([])
const cfgDialog = ref(false)
const cfgDraft = ref('')
const cfgOriginal = ref('')
const cfgTarget = ref<ServiceRow | null>(null)
const cfgDiff = ref('')
const bundles = ref<BundleRow[]>([])
const bundleDialog = ref(false)
const bundleDetail = ref<BundleRow | null>(null)
const bundleFile = ref('')
const artifacts = ref<ArtifactRow[]>([])
const rdyName = ref('nginx'); const rdyVersion = ref('1.27.2'); const rdyArch = ref('arm64')
const rdyResult = ref<{ state: string; suggestion: string } | null>(null)
const imp = ref({ name: 'nginx', version: '1.28.0', arch: 'arm64', os: 'CentOS 8', kind: 'pkg', path: '', sha256: '', source: 'public_backfill' })
const repoTab = ref('upload')
const staticRepoURL = typeof location !== 'undefined' ? `${location.protocol}//${location.hostname}:8081/` : 'http://127.0.0.1:8081/'
const pkgFile = ref<File | null>(null)
const pkgMeta = ref<PackageMeta>({ name: '', version: '', arch: '', os: '' })
const fetchUrl = ref('')
const fetchMeta = ref<PackageMeta>({ name: '', version: '', arch: '', os: '' })
const lastAdded = ref<ArtifactRow | null>(null)
const repoUploading = ref(false)

function inferPkgMeta(filename: string): PackageMeta {
  const base = filename.split('/').pop() || ''
  let format = ''
  let stem = base
  if (base.toLowerCase().endsWith('.rpm')) { format = 'rpm'; stem = base.slice(0, -4) }
  else if (base.toLowerCase().endsWith('.deb')) { format = 'deb'; stem = base.slice(0, -4) }
  else if (base.toLowerCase().endsWith('.tar.gz')) { format = 'tar.gz'; stem = base.slice(0, -7) }
  else if (base.toLowerCase().endsWith('.tgz')) { format = 'tar.gz'; stem = base.slice(0, -4) }
  const ver = (s: string) => (s.match(/^\d+(?:\.\d+)+/) || [s])[0]
  if (format === 'deb') {
    const [name = '', v = '', arch = ''] = stem.split('_')
    return { name, version: ver(v), arch, os: v.includes('ubuntu') ? 'Ubuntu' : 'Debian', format }
  }
  const arch = (stem.match(/(x86_64|aarch64|arm64|armv7hl|i686|noarch)$/i) || [''])[0]
  const head = arch ? stem.slice(0, -arch.length).replace(/-$/, '') : stem
  const [name = '', rest = ''] = format === 'rpm' ? head.split(/-(.+)/) : head.split(/-(.+)/)
  return {
    name, version: ver(rest), arch: arch || (format === 'tar.gz' ? 'src' : 'noarch'),
    os: format === 'tar.gz' ? 'any' : (rest.match(/el(\d+)/i) ? 'CentOS/RHEL ' + rest.match(/el(\d+)/i)![1] : 'Linux'),
    format,
  }
}
function onPkgFileChange(f: any) {
  pkgFile.value = f.raw || null
  pkgMeta.value = inferPkgMeta(f.raw?.name || '')
  lastAdded.value = null
}
function fmtSize(n: number) {
  if (!n) return '-'
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(2) + ' GiB'
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(2) + ' MiB'
  if (n >= 1 << 10) return (n / (1 << 10)).toFixed(1) + ' KiB'
  return n + ' B'
}
function copyText(text: string) {
  if (!text) return
  navigator.clipboard?.writeText(text).then(() => ElMessage.success('已复制')).catch(() => ElMessage.warning('复制失败，请手动选择'))
}
async function doUploadPkg() {
  if (!pkgFile.value) { ElMessage.warning('请先选择软件包'); return }
  syncCtx()
  repoUploading.value = true
  try {
    const form = new FormData()
    form.append('file', pkgFile.value)
    for (const [k, v] of Object.entries(pkgMeta.value)) if (v) form.append(k, v)
    lastAdded.value = await uploadArtifact(form)
    ElMessage.success('软件包已上传入库并登记 sha256')
    await loadAll()
  } catch (e) { err(e) } finally { repoUploading.value = false }
}
async function doFetchPkg() {
  if (!fetchUrl.value.trim()) { ElMessage.warning('请输入下载链接'); return }
  syncCtx()
  repoUploading.value = true
  try {
    lastAdded.value = await api<ArtifactRow>('/repo/fetch', 'POST', { url: fetchUrl.value.trim(), meta: fetchMeta.value })
    ElMessage.success('已从下载链接拉取入库')
    await loadAll()
  } catch (e) { err(e) } finally { repoUploading.value = false }
}
const hosts = ref<HostRow[]>([])
const hostForm = ref({ ip: '192.168.1.2', name: 'arm-node-01', arch: 'arm64', cpu: 16, mem_gb: 32, disk_gb: 500, nic_mbps: 1000, os: 'CentOS 8', source: 'Excel', cred_ref: 'vault:arm-node-01' })
const certs = ref<any[]>([])
const certForm = ref({ domain: 'demo.example.com', mode: 'external', cert_path: '/etc/nginx/certs/server.crt', key_path: '/etc/nginx/certs/server.key', cert_text: '', key_text: '' })
const audit = ref<AuditRow[]>([])
const mcpTools = ref<any[]>([])

async function loadAll() {
  try {
    const [s, b, a, h, c, u, m] = await Promise.all([
      api<ServiceRow[]>('/services'), api<BundleRow[]>('/bundles'),
      api<ArtifactRow[]>('/repo'), api<HostRow[]>('/hosts'),
      api<any[]>('/certs'), api<AuditRow[]>('/audit'), api<any>('/mcp/tools'),
    ])
    services.value = s; bundles.value = b; artifacts.value = a
    hosts.value = h; certs.value = c; audit.value = u; mcpTools.value = m.tools || []
  } catch (e) { err(e) }
}
async function openCfg(row: ServiceRow) {
  cfgTarget.value = row
  const d = await api<ServiceRow>(`/services/${row.id}`)
  cfgOriginal.value = d.config_text || ''; cfgDraft.value = cfgOriginal.value; cfgDiff.value = ''; cfgDialog.value = true
}
async function pushConfig() {
  if (!cfgTarget.value) return
  syncCtx()
  try {
    const r = await api<{ diff: string }>(`/services/${cfgTarget.value.id}/config/push`, 'POST', { config_text: cfgDraft.value })
    cfgDiff.value = r.diff; await loadAll(); ElMessage.success('配置已推送')
  } catch (e) { err(e) }
}
async function reloadService(row: ServiceRow) {
  try { await api(`/services/${row.id}/config/reload`, 'POST'); ElMessage.success('已触发重新加载') } catch (e) { err(e) }
}

// 从产物工作区导入：产物已实施成功但平台任务未判 SUCCESS 时手工登记档案
const importDialog = ref(false)
const importBusy = ref(false)
const importWS = ref<WorkspaceView | null>(null)
const importForm = reactive<ImportServiceRequest>({
  workspace_id: 0, target: '', name: '', version: '', mode: '',
  arch: '', os: '', ports: '', status: '待核验', task_id: '',
})
async function fillImportFromWorkspace() {
  const id = importForm.workspace_id
  if (!id) { importWS.value = null; return }
  try {
    const d = await api<WorkspaceView>(`/workspaces/${id}`)
    importWS.value = d
    const lp = d.latest_plan, pm = d.params || {}, h = d.env?.hosts?.[0]
    Object.assign(importForm, {
      name: lp?.slots?.service || d.service || '',
      version: lp?.slots?.version || pm['nginx_version'] || '',
      target: lp?.slots?.target || d.last_task?.target || h?.ip || pm['nginx_listen_ip'] || '',
      mode: lp?.slots?.mode || '',
      arch: lp?.slots?.arch || h?.arch || '',
      os: lp?.slots?.os || h?.os || '',
      ports: (lp?.slots?.ports || []).join(',') || pm['nginx_listen_port'] || '',
      status: '待核验',
      task_id: lp?.task_id || '',
    })
  } catch (e) { err(e) }
}
async function openImport() {
  importForm.workspace_id = currentWS.value?.id || workspaces.value[0]?.id || 0
  await fillImportFromWorkspace()
  importDialog.value = true
}
async function submitImport() {
  importBusy.value = true
  try {
    const d = await api<ServiceRow>('/services/import', 'POST', importForm)
    await loadAll()
    importDialog.value = false
    page.value = 'services'
    ElMessage.success(`已导入应用服务列表：${d.instance_id}；状态待核验，请点「状态」确认`)
  } catch (e) { err(e) } finally { importBusy.value = false }
}

// 小 CMDB：部署成功自动登记档案，启停操作需每次输入 SSH 凭据
const cmdbDialog = ref(false)
const cmdbTarget = ref<ServiceRow | null>(null)
const cmdbForm = reactive<ServiceCommandsRequest>({
  start_cmd: '', stop_cmd: '', restart_cmd: '', status_cmd: '', config_files: '', config_path: '',
})
const actionDialog = ref(false)
const actionTarget = ref<ServiceRow | null>(null)
const actionName = ref('')
const actionLabel = ref('')
const actionBusy = ref(false)
const actionResult = ref<ServiceActionResult | null>(null)
const actionCred = reactive({ target: '', port: 22, user: 'root', auth: 'password', password: '', private_key: '' })
const ACTION_LABELS: Record<string, string> = { start: '启动', stop: '关闭', restart: '重启', status: '状态检查' }

function fillCmdbForm(d: ServiceRow) {
  Object.assign(cmdbForm, {
    start_cmd: d.start_cmd || '', stop_cmd: d.stop_cmd || '',
    restart_cmd: d.restart_cmd || '', status_cmd: d.status_cmd || '',
    config_files: d.config_files || '', config_path: d.config_path || '',
  })
}
async function openCmdb(row: ServiceRow) {
  try {
    const d = await api<ServiceRow>(`/services/${row.id}`)
    cmdbTarget.value = d; fillCmdbForm(d); cmdbDialog.value = true
  } catch (e) { err(e) }
}
async function saveCmdb() {
  if (!cmdbTarget.value) return
  try {
    const d = await api<ServiceRow>(`/services/${cmdbTarget.value.id}/commands`, 'POST', cmdbForm)
    cmdbTarget.value = d; await loadAll(); ElMessage.success('服务档案已更新')
  } catch (e) { err(e) }
}
async function rebuildCmds() {
  if (!cmdbTarget.value) return
  try {
    const d = await api<ServiceRow>(`/services/${cmdbTarget.value.id}/commands/rebuild`, 'POST', {})
    cmdbTarget.value = d; fillCmdbForm(d); await loadAll()
    ElMessage.success('已从部署包重新提取启停命令')
  } catch (e) { err(e) }
}
function openAction(row: ServiceRow, action: string) {
  actionTarget.value = row; actionName.value = action
  actionLabel.value = ACTION_LABELS[action] || action
  actionCred.target = row.target; actionCred.port = 22; actionCred.user = 'root'
  actionCred.auth = 'password'; actionCred.password = ''; actionCred.private_key = ''
  actionResult.value = null; actionDialog.value = true
}
function actionCommand(): string {
  const t = actionTarget.value
  if (!t) return ''
  return ({ start: t.start_cmd, stop: t.stop_cmd, restart: t.restart_cmd, status: t.status_cmd } as Record<string, string>)[actionName.value] || ''
}
async function runAction() {
  if (!actionTarget.value) return
  if (!actionCred.user || (actionCred.auth === 'password' ? !actionCred.password : !actionCred.private_key)) {
    ElMessage.warning('请输入 SSH 用户名与密码/私钥'); return
  }
  actionBusy.value = true
  const ssh: SSHCred = {
    target: actionCred.target, port: Number(actionCred.port) || 22, user: actionCred.user,
    password: actionCred.auth === 'password' ? actionCred.password : undefined,
    private_key: actionCred.auth === 'key' ? actionCred.private_key : undefined,
  }
  try {
    const r = await api<any>(`/services/${actionTarget.value.id}/action`, 'POST', { action: actionName.value, ssh })
    actionResult.value = r.result || r
    if (actionResult.value?.exit_code === 0) ElMessage.success(`${actionLabel.value}执行成功，服务状态：${actionResult.value.status}`)
    else ElMessage.error(`${actionLabel.value}执行失败，详见输出日志`)
    await loadAll()
    if (cmdbTarget.value?.id === actionTarget.value.id) {
      const d = await api<ServiceRow>(`/services/${actionTarget.value.id}`)
      cmdbTarget.value = d; fillCmdbForm(d)
    }
  } catch (e) { err(e) } finally {
    actionCred.password = ''; actionCred.private_key = ''; actionBusy.value = false
  }
}
async function openBundle(row: BundleRow) {
  const d = await api<BundleRow>(`/bundles/${row.id}`)
  bundleDetail.value = d; bundleFile.value = Object.keys(d.files || {})[0] || ''; bundleDialog.value = true
}
function reuseBundle() {
  if (!bundleDetail.value) return
  page.value = 'chat'
  prompt.value = `部署 ${bundleDetail.value.name} ${bundleDetail.value.version} 到 192.168.1.2，直接部署到服务器`
  bundleDialog.value = false
  ElMessage.info('已填入需求，请核对工作区、目标 IP 与参数')
}
async function checkReadiness() {
  try { rdyResult.value = await api(`/repo/readiness?name=${rdyName.value}&version=${rdyVersion.value}&arch=${rdyArch.value}`) } catch (e) { err(e) }
}
async function importArtifact() {
  syncCtx()
  try { await api('/repo/import', 'POST', { ...imp.value, role: role.value }); ElMessage.success('制品已入库'); await loadAll() } catch (e) { err(e) }
}
async function importHost() {
  syncCtx()
  try { await api('/hosts/import', 'POST', [{ ...hostForm.value, role: role.value }]); ElMessage.success('资源池已入库'); await loadAll() } catch (e) { err(e) }
}
async function saveCert() {
  syncCtx()
  try {
    await api(certForm.value.mode === 'managed' ? '/certs/upload' : '/certs/bind', 'POST', { ...certForm.value, role: role.value })
    ElMessage.success('证书策略已保存'); await loadAll()
  } catch (e) { err(e) }
}

onMounted(async () => {
  await Promise.all([loadWorkspaces(), loadTemplates(), loadLLM(), loadAll()])
})
</script>

<template>
  <div class="op-shell">
    <div class="op-top">
      <div class="op-brand">OPDeploy <small>自定义模板 + AI 驱动的通用 Linux 部署实施平台</small></div>
      <el-select v-model="env" size="small" style="width: 118px" @change="syncCtx">
        <el-option label="Staging" value="staging" />
        <el-option label="生产" value="prod" />
      </el-select>
      <el-select v-model="role" size="small" style="width: 124px" @change="syncCtx">
        <el-option label="管理员" value="admin" />
        <el-option label="运维工程师" value="engineer" />
        <el-option label="审计只读" value="auditor" />
      </el-select>
      <el-tag size="small" :type="llmEnabled ? 'success' : 'warning'">
        {{ llmEnabled ? '大模型已配置' : '大模型未配置' }}
      </el-tag>
      <el-button v-if="!llmEnabled" size="small" type="warning" plain @click="page = 'settings'">去配置大模型</el-button>
    </div>

    <div class="op-body">
      <div class="op-nav">
        <div v-for="n in NAV" :key="n.id" class="op-nav-item" :class="{ active: page === n.id }" @click="page = n.id">
          {{ n.label }}
        </div>
      </div>

      <div class="op-main">
        <!-- 对话实施台 -->
        <div v-if="page === 'chat'" class="op-chat-layout">
          <div class="op-card">
            <div class="op-card-hd">
              产物工作区（人工核对）
              <el-tag v-if="plan" size="small" :type="plan.gate?.pass_all ? 'success' : 'danger'">
                {{ plan.gate?.pass_all ? '6 门禁通过' : '门禁阻断' }}
              </el-tag>
              <span style="margin-left:auto" class="op-muted">{{ plan?.stage || '待生成' }}</span>
            </div>
            <div class="op-card-bd">
              <div class="op-row" style="margin-bottom:10px">
                <el-select :model-value="currentWS?.id" size="small" style="width:190px" placeholder="选择工作区" @update:model-value="selectWorkspace($event)">
                  <el-option v-for="w in workspaces" :key="w.id" :label="`${w.name} (${w.service})`" :value="w.id" />
                </el-select>
                <el-button size="small" type="primary" plain @click="showNewWS = true">新建工作区</el-button>
                <el-button size="small" type="danger" plain :disabled="!currentWS" @click="deleteWorkspace">删除工作区</el-button>
                <el-button size="small" type="warning" plain :disabled="!currentWS" @click="showProbe = true; showParams = true">环境采集</el-button>
                <el-button v-if="currentWS" size="small" link :type="envSnapshot?.hosts?.length ? 'success' : 'warning'" @click="showProbe = true">
                  {{ envSnapshot?.hosts?.length ? `已采集环境 ${envSnapshot.hosts.filter(h => h.reachable).length}/${envSnapshot.hosts.length}` : '⚠ 未采集环境，AI 将盲猜' }}
                </el-button>
                <el-button size="small" plain :disabled="!currentWS" @click="showNodes = !showNodes">{{ showNodes ? '收起' : '展开' }}节点/模板</el-button>
              </div>

              <div v-if="currentWS && showProbe" style="border:1px solid #d9e6f5;border-radius:6px;padding:10px;margin-bottom:10px;background:#f4f8fd">
                <div class="op-row" style="margin-bottom:8px">
                  <b>目标服务器真实环境（AI 生成依据）</b>
                  <span class="op-muted" style="margin-left:auto">{{ envSnapshot?.collected_at ? '采集时间：' + new Date(envSnapshot.collected_at).toLocaleString() : '尚未采集' }}</span>
                  <el-button size="small" plain @click="showProbe = false">收起</el-button>
                </div>
                <div class="op-row" style="margin-bottom:8px">
                  <el-input v-model="params.target" size="small" style="width:150px" placeholder="目标 IP" />
                  <el-input-number v-model="cred.port" size="small" :min="1" :max="65535" controls-position="right" style="width:92px" />
                  <el-input v-model="cred.user" size="small" style="width:100px" placeholder="SSH 用户" />
                  <el-select v-model="cred.auth" size="small" style="width:105px">
                    <el-option label="密码认证" value="password" />
                    <el-option label="私钥认证" value="key" />
                    <el-option label="免密/Vault" value="none" />
                  </el-select>
                  <el-input v-if="cred.auth === 'password'" v-model="cred.password" size="small" type="password" show-password style="width:180px" placeholder="SSH 密码（仅本次采集）" />
                  <el-input v-else-if="cred.auth === 'key'" v-model="cred.private_key" size="small" type="textarea" :rows="1" style="width:200px" placeholder="私钥 PEM" />
                  <el-button size="small" type="warning" :loading="probing" @click="collectEnv()">开始采集</el-button>
                </div>
                <div v-if="!envSnapshot?.hosts?.length" class="op-muted">
                  尚未采集环境。建议先在下方填写 SSH 账号/密码并点「采集服务器环境」，AI 将按真实 OS、包管理器、架构、可用源、实际 IPv4 与已装版本编写 playbook，大幅减少运行期报错。
                </div>
                <div v-for="h in envSnapshot?.hosts || []" :key="h.ip" style="margin-bottom:8px;font-size:12px">
                  <div class="op-row">
                    <el-tag size="small" :type="h.reachable ? 'success' : 'danger'">{{ h.ip }} {{ h.reachable ? '可达' : '不可达' }}</el-tag>
                    <span v-if="h.reachable">{{ envSummary(h) }}</span>
                    <span v-else class="op-muted">{{ h.error || 'SSH 连接失败' }}</span>
                  </div>
                  <div v-if="h.reachable && !h.facts_parsed" class="op-muted" style="margin-top:4px;color:#b45309">
                    环境事实未解析：控制端 stdout callback 不兼容，本次不采信任何源/网络可达性结论；请重新采集环境。
                  </div>
                  <div v-if="h.reachable && h.facts_parsed" class="op-muted" style="margin-top:4px">
                    实际 IPv4：{{ (h.ipv4 || []).join(', ') || '未知' }} · 服务管理：{{ h.service_mgr || '?' }} · SELinux：{{ h.selinux || '?' }} · firewalld：{{ h.firewall || '?' }}
                    · 系统源：{{ h.repo_ok ? '可用' : '异常' }} · 平台仓库：{{ h.platform_repo_ok ? '可达' : '不可达' }} · 公网出口：{{ h.outbound_ok ? '有' : '无' }}
                    <span v-if="h.service_installed?.length"> · 已装同服务：{{ h.service_installed.map(p => `${p.name} ${p.version}(${p.managed_by})`).join('、') }}</span>
                    <span v-if="h.listening_ports?.length"> · 监听端口：{{ h.listening_ports.join(', ') }}</span>
                  </div>
                  <div v-for="(w, i) in h.warnings || []" :key="i" class="op-muted" style="color:#b45309;margin-top:2px">⚠ {{ w }}</div>
                </div>
              </div>

              <div v-if="currentWS && showNodes" style="border:1px solid #e4e8ee;border-radius:6px;padding:10px;margin-bottom:10px;background:#fafbfc">
                <div class="op-row" style="margin-bottom:8px">
                  <span class="op-muted">绑定自定义模板：</span>
                  <el-select v-model="currentWS.template_id" size="small" style="width:230px" clearable placeholder="不绑定（自由/AI 模式）">
                    <el-option v-for="t in templates" :key="t.id" :label="t.name" :value="t.id" />
                  </el-select>
                  <el-button size="small" type="primary" @click="bindTemplate">按模板生成</el-button>
                </div>
                <div class="op-muted" style="margin-bottom:4px">集群节点（每行：IP | Ansible组 | 角色 | key=value;key=value）</div>
                <el-input v-model="nodesText" type="textarea" :rows="3" class="mono" placeholder="172.28.68.10 | primary | leader | node_id=1&#10;172.28.68.11 | workers | follower | node_id=2" />
                <div class="op-muted" v-pre style="margin:8px 0 4px">模板参数与自定义变量（每行 key=value，模板中用 {{ tpl.key }} 引用）</div>
                <el-input v-model="wsParamsText" type="textarea" :rows="3" class="mono" placeholder="http_port=8080" />
                <div class="op-row" style="margin-top:8px">
                  <el-button size="small" type="primary" @click="saveWorkspaceMeta">保存工作区配置</el-button>
                  <span class="op-muted">工作区按服务/集群独立隔离，只有手动确认并填原因才会删除</span>
                </div>
              </div>

              <template v-if="plan && fileNames.length">
                <div class="op-row" style="margin-bottom:8px">
                  <el-button size="small" plain @click="showParams = !showParams">{{ showParams ? '收起' : '展开' }}参数与凭据（人工调整）</el-button>
                  <el-tag size="small" type="info">产物来源：{{ plan.source || 'ai' }} / 制品：{{ plan.artifact_plan?.source || 'auto' }}</el-tag>
                  <el-button size="small" style="margin-left:auto" @click="saveAsTemplate">沉淀为自定义模板</el-button>
                </div>
                <div v-if="showParams" style="border:1px solid #e4e8ee;border-radius:6px;padding:10px;margin-bottom:10px;background:#fafbfc">
                  <div class="op-muted" style="margin-bottom:8px">{{ plan.artifact_plan?.reason }}</div>
                  <div class="op-row" style="margin-bottom:8px">
                    <el-input v-model="params.target" size="small" style="width:150px" placeholder="主目标 IP" />
                    <el-input-number v-model="cred.port" size="small" :min="1" :max="65535" controls-position="right" style="width:92px" />
                    <el-input v-model="cred.user" size="small" style="width:100px" placeholder="SSH 用户" />
                    <el-select v-model="cred.auth" size="small" style="width:105px">
                      <el-option label="密码认证" value="password" />
                      <el-option label="私钥认证" value="key" />
                      <el-option label="免密/Vault" value="none" />
                    </el-select>
                    <el-input v-if="cred.auth === 'password'" v-model="cred.password" size="small" type="password" show-password style="width:180px" placeholder="SSH 密码（仅本次执行）" />
                    <el-input v-else-if="cred.auth === 'key'" v-model="cred.private_key" size="small" type="textarea" :rows="1" style="width:200px" placeholder="私钥 PEM" />
                  </div>
                  <div class="op-row" style="margin-bottom:8px">
                    <el-input v-model="params.version" size="small" style="width:110px" placeholder="锁定版本" />
                    <el-input v-model="params.arch" size="small" style="width:100px" placeholder="架构" />
                    <el-select v-model="params.artifact_source" size="small" style="width:275px">
                      <el-option label="自动：软件仓库 → 公网 rpm → yum" value="auto" />
                      <el-option label="仅软件仓库匹配 rpm（失败自动回退）" value="local_repo" />
                      <el-option label="公网官方源 rpm（自动解依赖）" value="public_rpm" />
                      <el-option label="系统 yum/dnf 源（自动解依赖）" value="yum" />
                    </el-select>
                    <el-button size="small" type="primary" :loading="busy" @click="applyParams">应用参数并重跑门禁</el-button>
                  </div>
                  <div class="op-muted">账号密码经内存环境变量注入，不进对话、剧本、部署包、日志或磁盘；填写后点上方「环境采集」可让 AI 按目标机真实环境编写 playbook，避免盲猜 OS/源/IP 导致反复报错</div>
                </div>
                <el-tabs v-model="activeFile" type="card" size="small">
                  <el-tab-pane v-for="f in fileNames" :key="f" :label="f.split('/').pop()" :name="f" />
                </el-tabs>
                <div class="op-row" style="margin-bottom: 8px">
                  <el-button size="small" @click="toggleEdit">{{ editMode ? '退出编辑' : '编辑当前文件' }}</el-button>
                  <el-button v-if="editMode" size="small" type="primary" @click="saveFileEdit">保存并重跑门禁</el-button>
                  <el-button size="small" @click="copyCurrent">复制</el-button>
                  <el-button size="small" @click="downloadCurrent">下载</el-button>
                  <el-button size="small" @click="doDryRun">语法检查 / 产物一致性预检</el-button>
                </div>
                <textarea v-if="editMode" v-model="fileDraft" class="mono" style="width:100%;min-height:300px;box-sizing:border-box;font-size:12px;line-height:1.5;padding:8px;border:1px solid #dcdfe6;border-radius:4px" />
                <pre v-else class="op-code">{{ currentFile }}</pre>
                <div style="margin-top: 10px">
                  <div v-for="c in plan.gate?.checks || []" :key="c.id" class="op-gate" :class="c.pass ? 'pass' : 'fail'">
                    <b>{{ c.id }}</b> {{ c.name }} — {{ c.detail }}
                  </div>
                  <div v-for="(w, i) in plan.gate?.warnings || []" :key="i" class="op-muted" style="margin-top:4px">⚠ {{ w }}</div>
                </div>
                <div class="op-row" style="margin-top: 12px">
                  <el-checkbox v-model="reviewed" :disabled="!plan.gate?.pass_all" @change="doReview">已逐项打开核对无误</el-checkbox>
                  <el-checkbox v-if="env === 'prod'" v-model="confirmProd">生产二次确认</el-checkbox>
                </div>
                <div class="op-row" style="margin-top: 10px">
                  <el-button type="primary" :disabled="!reviewed || !plan.gate?.pass_all || busy || deploying" :loading="busy || deploying" @click="doDeploy">{{ deploying ? '后台执行中…' : '执行部署（Ansible）' }}</el-button>
                  <el-button v-if="deploying" type="danger" plain @click="cancelDeploy">取消执行</el-button>
                  <el-button @click="showTask = !showTask">任务日志 / 诊断</el-button>
                </div>
                <div v-if="showTask && task" style="margin-top: 10px">
                  <el-tag :type="task.status === 'SUCCESS' ? 'success' : (task.status === 'RUNNING' ? 'warning' : 'danger')" size="small">
                    {{ task.task_id }} · {{ task.status }} · rc={{ task.exit_code }} · probe={{ task.probe_ok }}
                  </el-tag>
                  <span v-if="deploying" class="op-muted" style="margin-left:8px">后台独立执行中，日志每秒刷新；关闭页面不会中断远程任务</span>
                  <pre class="op-code" style="margin-top:8px">{{ (task.logs || []).join('\n') }}</pre>
                  <pre v-if="task.diagnosis" class="op-code" style="margin-top:8px">{{ task.diagnosis }}</pre>
                </div>
              </template>
              <div v-else class="op-muted">
                {{ currentWS ? '在右侧描述部署需求让 AI 生成 playbook，或绑定自定义模板生成产物；所有产物都可手工编辑。' : '请先新建工作区（按服务/集群隔离对话与产物）。' }}
              </div>
            </div>
          </div>

          <div class="op-card">
            <div class="op-card-hd">
              {{ currentWS ? `对话实施台 · ${currentWS.name}` : '对话实施台' }}
              <span style="margin-left:auto" class="op-muted">Agent / MCP</span>
            </div>
            <div class="op-card-bd">
              <div v-for="(m, i) in messages" :key="i" class="op-msg" :class="m.role">
                <div class="meta">{{ m.role === 'user' ? '我' : 'OPDeploy Agent' }}</div>{{ m.text }}
              </div>
              <div v-if="analysis" style="border:1px solid #f5c2c7;border-radius:6px;padding:10px;margin-top:10px;background:#fff5f5">
                <div class="op-row"><b>报错分析（{{ analysis.source === 'ai' ? 'AI 大模型' : '规则兜底' }}）</b>
                  <el-button v-if="analysis.patches && Object.keys(analysis.patches).length" size="small" type="primary" style="margin-left:auto" @click="applyAnalysis">应用 AI 修正</el-button>
                </div>
                <div style="margin-top:6px">根因：{{ analysis.cause || analysis.summary }}</div>
                <div v-for="(s, i) in analysis.suggestions" :key="i" class="op-muted">- {{ s }}</div>
                <div v-if="analysis.notice" class="op-muted" style="margin-top:8px;white-space:pre-wrap">{{ analysis.notice }}</div>
              </div>
            </div>
            <div style="padding: 10px 14px; border-top: 1px solid #eef1f5">
              <el-input v-model="prompt" type="textarea" :rows="3" :disabled="!currentWS" placeholder="描述部署需求：服务、版本、节点 IP、集群角色与配置要求（任意服务，不限制内置模板）" @keyup.ctrl.enter="sendPrompt()" />
              <div class="op-row" style="margin-top: 8px">
                <el-button type="primary" :loading="busy" :disabled="!currentWS" @click="sendPrompt()">发送 / 生成修正</el-button>
                <el-button size="small" type="warning" plain :disabled="!currentWS || busy" @click="analyzeError">让 AI 分析报错</el-button>
                <el-checkbox v-model="allowCleanup" size="small" style="margin-left:10px">允许清理已有服务</el-checkbox>
              </div>
              <el-input v-model="analysisQuestion" size="small" style="margin-top:8px" placeholder="可选：补充报错现象或问题，再点「让 AI 分析报错」" />
              <div class="op-muted" style="margin-top:6px">Ctrl+Enter 发送 · 禁止输入明文口令 · 对话与产物仅作用于当前工作区</div>
              <div class="op-muted" style="margin-top:4px">软件仓库由平台自动注入（{{ plan?.repo_base_url || '读取中' }}），只需说包名/版本/架构 AI 即可定位制品；默认禁止 AI 擅自卸载/停服/删除目标机已有服务，仅在上方勾选确认后才允许生成清理任务。</div>
            </div>
          </div>
        </div>

        <!-- 自定义模板库 -->
        <div v-else-if="page === 'templates'" class="op-card">
          <div class="op-card-hd">
            自定义模板库（任意服务 / 任意集群拓扑，完全自定义可控）
            <el-button size="small" type="primary" style="margin-left:auto" @click="openTplNew">新建空白模板</el-button>
            <el-button size="small" plain @click="importStarter">导入 nginx 示例模板</el-button>
          </div>
          <div class="op-card-bd">
            <div class="op-muted" style="margin-bottom:10px">
              模板 = playbook / 配置模板 / 变量默认值 / 参数定义 / 节点拓扑。参数占位符写 <code v-pre>{{ tpl.参数名 }}</code>，绑定工作区后改参数即可渲染；也可让 AI 基于模板继续修改。平台不预置各服务蓝图。
            </div>
            <el-table :data="templates" size="small" border>
              <el-table-column prop="name" label="模板名称" min-width="180" />
              <el-table-column prop="service" label="服务" width="120" />
              <el-table-column prop="architecture" label="架构" width="110" />
              <el-table-column prop="source" label="来源" width="100" />
              <el-table-column prop="description" label="说明" min-width="200" />
              <el-table-column label="操作" width="160">
                <template #default="{ row }">
                  <el-button link type="primary" size="small" @click="openTplEdit(row)">编辑</el-button>
                  <el-button link type="danger" size="small" @click="deleteTpl(row)">删除</el-button>
                </template>
              </el-table-column>
            </el-table>
            <div v-if="!templates.length" class="op-muted" style="margin-top:12px">尚无自定义模板。可新建空白模板、导入示例，或在对话实施台把成功产物「沉淀为自定义模板」。</div>
          </div>
        </div>

        <!-- 应用服务列表 -->
        <div v-else-if="page === 'services'" class="op-card">
          <div class="op-card-hd">应用服务列表（部署成功自动登记 CMDB 档案）
            <el-button size="small" type="primary" style="margin-left:auto" @click="openImport">从产物工作区导入</el-button>
            <el-button size="small" @click="loadAll">刷新</el-button>
          </div>
          <div class="op-card-bd">
            <div class="op-muted" style="margin-bottom:10px">
              启停/状态检查需每次输入 SSH 用户名与密码（凭据仅内存注入，不入库、不进日志）；命令来自部署产物 commands.sh，可在「详情」中修正。
            </div>
            <el-table :data="services" size="small" border>
              <el-table-column prop="name" label="服务名称" width="110" />
              <el-table-column prop="version" label="版本" width="90" />
              <el-table-column prop="target" label="服务器 IP" width="130" />
              <el-table-column prop="mode" label="形态" width="80" />
              <el-table-column prop="ports" label="端口" width="80" />
              <el-table-column prop="status" label="状态" width="95">
                <template #default="{ row }">
                  <el-tag size="small" :type="row.status === '运行中' ? 'success' : (row.status === '已停止' ? 'info' : 'warning')">{{ row.status }}</el-tag>
                </template>
              </el-table-column>
              <el-table-column prop="config_path" label="配置文件位置" min-width="220" show-overflow-tooltip />
              <el-table-column label="启动 / 关闭命令" min-width="230" show-overflow-tooltip>
                <template #default="{ row }">
                  <span class="mono">{{ row.start_cmd || '—' }} / {{ row.stop_cmd || '—' }}</span>
                </template>
              </el-table-column>
              <el-table-column prop="task_id" label="部署任务" width="170" show-overflow-tooltip />
              <el-table-column label="最近操作" width="140">
                <template #default="{ row }">
                  <span v-if="row.last_action">{{ ACTION_LABELS[row.last_action] || row.last_action }} · {{ row.last_action_by }}</span>
                  <span v-else class="op-muted">—</span>
                </template>
              </el-table-column>
              <el-table-column label="操作" width="330" fixed="right">
                <template #default="{ row }">
                  <el-button link type="success" size="small" @click="openAction(row, 'start')">启动</el-button>
                  <el-button link type="danger" size="small" @click="openAction(row, 'stop')">关闭</el-button>
                  <el-button link type="warning" size="small" @click="openAction(row, 'restart')">重启</el-button>
                  <el-button link type="primary" size="small" @click="openAction(row, 'status')">状态</el-button>
                  <el-button link type="primary" size="small" @click="openCmdb(row)">详情 / 档案</el-button>
                  <el-button link type="primary" size="small" @click="openCfg(row)">改配置</el-button>
                  <el-button link size="small" @click="reloadService(row)">重载</el-button>
                </template>
              </el-table-column>
            </el-table>
            <div v-if="!services.length" class="op-muted" style="margin-top:12px">尚无已部署服务。部署成功后会自动写入服务名称、版本、IP、启停命令与配置路径；若产物已在目标机实施成功但平台任务判为失败，点「从产物工作区导入」手工登记档案。</div>
          </div>
        </div>

        <!-- 应用部署包 -->
        <div v-else-if="page === 'bundles'" class="op-card">
          <div class="op-card-hd">应用部署包（部署成功自动打包）</div>
          <div class="op-card-bd">
            <div v-for="b in bundles" :key="b.id" style="border:1px solid #e4e8ee;border-radius:8px;padding:12px;margin-bottom:10px">
              <div class="op-row">
                <b>{{ b.name }} {{ b.version }}</b><el-tag size="small">{{ b.mode }}</el-tag>
                <el-button size="small" style="margin-left:auto" @click="openBundle(b)">查看详情</el-button>
              </div>
              <div class="op-muted" style="margin-top:6px">{{ b.adapt_info }}</div>
              <div class="mono op-muted" style="margin-top:4px">sha256: {{ b.sha256 }} · task: {{ b.task_id }}</div>
            </div>
            <div v-if="!bundles.length" class="op-muted">尚无部署包。</div>
          </div>
        </div>

        <!-- 软件仓库 -->
        <div v-else-if="page === 'repo'" class="op-card">
          <div class="op-card-hd">软件仓库（rpm / deb / tar.gz 静态仓 + OCI Registry）</div>
          <div class="op-card-bd">
            <div class="op-row" style="margin-bottom:10px">
              <span class="op-muted">静态仓库：</span>
              <el-link :href="staticRepoURL" target="_blank" type="primary" class="mono">{{ staticRepoURL }}</el-link>
              <span class="op-muted">支持 .rpm（CentOS/RHEL）、.deb（Ubuntu/Debian）、.tar.gz/.tgz（源码编译包），单包上限 2GB，自动计算 sha256 并写入 catalog.json</span>
            </div>

            <el-tabs v-model="repoTab" size="small">
              <el-tab-pane label="手动上传软件包" name="upload">
                <el-upload
                  drag
                  :auto-upload="false"
                  :limit="1"
                  accept=".rpm,.deb,.tar.gz,.tgz"
                  :on-change="onPkgFileChange"
                  style="width:100%"
                >
                  <div class="el-upload__text">将软件包拖到此处，或 <em>点击选择文件</em>（rpm / deb / tar.gz）</div>
                </el-upload>
                <div class="op-row" style="margin-top:10px">
                  <span class="op-muted">元数据（留空自动从文件名推断，可手动修改）：</span>
                  <el-input v-model="pkgMeta.name" size="small" style="width:120px" placeholder="name" />
                  <el-input v-model="pkgMeta.version" size="small" style="width:110px" placeholder="version" />
                  <el-input v-model="pkgMeta.arch" size="small" style="width:100px" placeholder="arch" />
                  <el-input v-model="pkgMeta.os" size="small" style="width:130px" placeholder="os" />
                  <el-tag size="small" type="info">{{ pkgMeta.format || '格式由扩展名决定' }}</el-tag>
                  <el-button size="small" type="primary" :loading="repoUploading" @click="doUploadPkg">上传并入库</el-button>
                </div>
              </el-tab-pane>

              <el-tab-pane label="URL 下载到仓库" name="fetch">
                <div class="op-row">
                  <el-input v-model="fetchUrl" size="small" style="flex:1;min-width:360px" placeholder="https://.../nginx-1.27.2-1.el7.x86_64.rpm 或 .deb / .tar.gz 下载链接" />
                  <el-button size="small" type="primary" :loading="repoUploading" @click="doFetchPkg">下载并入库</el-button>
                </div>
                <div class="op-row" style="margin-top:10px">
                  <span class="op-muted">可选覆盖元数据（留空按链接文件名自动推断）：</span>
                  <el-input v-model="fetchMeta.name" size="small" style="width:120px" placeholder="name" />
                  <el-input v-model="fetchMeta.version" size="small" style="width:110px" placeholder="version" />
                  <el-input v-model="fetchMeta.arch" size="small" style="width:100px" placeholder="arch" />
                  <el-input v-model="fetchMeta.os" size="small" style="width:130px" placeholder="os" />
                </div>
                <div class="op-muted" style="margin-top:8px">安全限制：仅 http/https，禁止本机/环回/云元数据地址，最多 5 次重定向，单包 2GB 上限；审计日志不记录 URL 中的 query 参数。</div>
              </el-tab-pane>

              <el-tab-pane label="就绪检查 / 手工登记" name="manual">
                <div class="op-row" style="margin-bottom:10px">
                  <el-input v-model="rdyName" size="small" style="width:110px" placeholder="服务名" />
                  <el-input v-model="rdyVersion" size="small" style="width:110px" placeholder="版本" />
                  <el-input v-model="rdyArch" size="small" style="width:110px" placeholder="架构" />
                  <el-button size="small" type="primary" @click="checkReadiness">制品就绪检查</el-button>
                </div>
                <div v-if="rdyResult" class="op-gate" :class="rdyResult.state === 'ready' ? 'pass' : 'fail'">{{ rdyResult.state }} — {{ rdyResult.suggestion }}</div>
                <div class="op-row" style="margin-top:10px">
                  <el-input v-model="imp.name" size="small" style="width:100px" placeholder="name" />
                  <el-input v-model="imp.version" size="small" style="width:90px" placeholder="version" />
                  <el-input v-model="imp.arch" size="small" style="width:90px" placeholder="arch" />
                  <el-input v-model="imp.kind" size="small" style="width:80px" placeholder="kind" />
                  <el-input v-model="imp.sha256" size="small" style="width:240px" placeholder="64 位 sha256" />
                  <el-button size="small" type="primary" @click="importArtifact">校验入库</el-button>
                </div>
              </el-tab-pane>
            </el-tabs>

            <div v-if="lastAdded" style="margin-top:12px;padding:10px 12px;background:#f0f9ff;border:1px solid #bae6fd;border-radius:6px">
              <div class="op-row" style="margin-bottom:6px">
                <el-tag size="small" type="success">已入库</el-tag>
                <b>{{ lastAdded.name }} {{ lastAdded.version }} / {{ lastAdded.arch }} / {{ lastAdded.format }}</b>
                <span class="op-muted">{{ fmtSize(lastAdded.file_size) }} · sha256 {{ lastAdded.sha256.slice(0, 16) }}...</span>
              </div>
              <div class="op-row" style="margin-bottom:4px">
                <span class="op-muted">仓库地址：</span><code class="mono">{{ lastAdded.url }}</code>
                <el-button size="small" text @click="copyText(lastAdded.url)">复制</el-button>
              </div>
              <div class="op-row">
                <span class="op-muted">安装命令：</span><code class="mono">{{ lastAdded.install_cmd }}</code>
                <el-button size="small" text @click="copyText(lastAdded.install_cmd)">复制</el-button>
              </div>
            </div>

            <el-divider>仓库制品清单（{{ artifacts.length }}）</el-divider>
            <el-table :data="artifacts" size="small" border>
              <el-table-column prop="name" label="制品" width="110" />
              <el-table-column prop="version" label="版本" width="100" />
              <el-table-column prop="arch" label="架构" width="90" />
              <el-table-column prop="format" label="格式" width="80" />
              <el-table-column prop="os" label="系统" width="120" />
              <el-table-column label="大小" width="90">
                <template #default="{ row }">{{ fmtSize(row.file_size) }}</template>
              </el-table-column>
              <el-table-column prop="upload_mode" label="来源" width="80" />
              <el-table-column prop="path" label="仓库路径" min-width="200" show-overflow-tooltip />
              <el-table-column prop="sha256" label="sha256" width="130" show-overflow-tooltip />
              <el-table-column label="操作" width="160" fixed="right">
                <template #default="{ row }">
                  <el-button size="small" text @click="copyText(row.url)">复制链接</el-button>
                  <el-button size="small" text @click="copyText(row.install_cmd)">安装命令</el-button>
                </template>
              </el-table-column>
            </el-table>
          </div>
        </div>

        <!-- 资源池 -->
        <div v-else-if="page === 'hosts'" class="op-card">
          <div class="op-card-hd">资源池（Excel / 网段扫描 / CMDB，按 IP 去重）</div>
          <div class="op-card-bd">
            <el-table :data="hosts" size="small" border>
              <el-table-column prop="ip" label="IP" width="130" />
              <el-table-column prop="name" label="主机" width="130" />
              <el-table-column prop="arch" label="架构" width="90" />
              <el-table-column prop="cpu" label="核数" width="70" />
              <el-table-column prop="mem_gb" label="内存G" width="80" />
              <el-table-column prop="disk_gb" label="磁盘G" width="80" />
              <el-table-column prop="nic_mbps" label="网卡Mbps" width="100" />
              <el-table-column prop="source" label="来源" width="100" />
              <el-table-column prop="cred_ref" label="凭据引用" min-width="140" />
            </el-table>
            <el-divider>导入主机（仅 Vault 引用名，禁明文口令）</el-divider>
            <div class="op-row">
              <el-input v-model="hostForm.ip" size="small" style="width:130px" placeholder="IP" />
              <el-input v-model="hostForm.name" size="small" style="width:120px" placeholder="名称" />
              <el-input v-model="hostForm.arch" size="small" style="width:100px" placeholder="arm64/x86_64/C86" />
              <el-input-number v-model="hostForm.cpu" size="small" :min="1" />
              <el-input-number v-model="hostForm.mem_gb" size="small" :min="1" />
              <el-select v-model="hostForm.source" size="small" style="width:110px">
                <el-option label="Excel" value="Excel" />
                <el-option label="网段扫描" value="网段扫描" />
                <el-option label="CMDB" value="CMDB" />
              </el-select>
              <el-button size="small" type="primary" @click="importHost">导入 / 更新</el-button>
            </div>
          </div>
        </div>

        <!-- 平台设置 -->
        <div v-else class="op-card">
          <div class="op-card-hd">平台设置 · 大模型 / SSL 双模式 / MCP Server / 审计</div>
          <div class="op-card-bd">
            <el-divider>大模型配置（OpenAI 兼容：DeepSeek / Ollama / 本地模型，保存即时生效）</el-divider>
            <div class="op-row" style="margin-bottom:8px">
              <el-input v-model="llmCfg.base_url" size="small" style="width:260px" placeholder="Base URL，如 https://api.deepseek.com/v1" />
              <el-input v-model="llmCfg.api_key" size="small" type="password" show-password style="width:240px" :placeholder="llmCfg.has_api_key ? '已保存，留空不修改' : 'API Key'" />
              <el-input v-model="llmCfg.model" size="small" style="width:150px" placeholder="模型名，如 deepseek-chat" />
              <el-input v-model="llmCfg.diag_model" size="small" style="width:150px" placeholder="诊断模型（可选）" />
              <el-select v-model="llmCfg.mode" size="small" style="width:110px">
                <el-option label="单模型" value="single" />
                <el-option label="按场景路由" value="routing" />
              </el-select>
            </div>
            <div class="op-row" style="margin-bottom:8px">
              <el-checkbox v-model="llmClearKey">清除已保存的 API Key</el-checkbox>
              <el-button size="small" type="primary" @click="saveLLM">保存并生效</el-button>
              <el-button size="small" @click="testLLM">测试连通性</el-button>
              <span class="op-muted">API Key 使用 VAULT_MASTER_KEY 加密落库、界面不回传明文；未配置时对话生成与报错分析会明确提示并给规则兜底，不会静默</span>
            </div>
            <el-divider>对外 MCP Server 工具声明（双向 MCP）</el-divider>
            <div v-for="t in mcpTools" :key="t.name" class="op-muted" style="margin-bottom:4px">
              <b class="mono">{{ t.name }}</b> — {{ t.description }}
            </div>
            <el-divider>SSL 证书双模式</el-divider>
            <div class="op-row">
              <el-input v-model="certForm.domain" size="small" style="width:170px" placeholder="域名" />
              <el-select v-model="certForm.mode" size="small" style="width:130px">
                <el-option label="现场路径引用" value="external" />
                <el-option label="平台加密托管" value="managed" />
              </el-select>
              <template v-if="certForm.mode === 'external'">
                <el-input v-model="certForm.cert_path" size="small" style="width:220px" placeholder="证书路径" />
                <el-input v-model="certForm.key_path" size="small" style="width:220px" placeholder="私钥路径" />
              </template>
              <template v-else>
                <el-input v-model="certForm.cert_text" size="small" style="width:220px" placeholder="证书 PEM 内容" />
                <el-input v-model="certForm.key_text" size="small" type="password" style="width:220px" placeholder="私钥 PEM 内容" />
              </template>
              <el-button size="small" type="primary" @click="saveCert">保存</el-button>
            </div>
            <el-divider>审计日志（无明文凭据）</el-divider>
            <el-table :data="audit" size="small" border max-height="280">
              <el-table-column prop="created_at" label="时间" width="170" />
              <el-table-column prop="action" label="动作" width="140" />
              <el-table-column prop="target" label="对象" width="150" />
              <el-table-column prop="role" label="角色" width="100" />
              <el-table-column prop="result" label="结果" width="100" />
              <el-table-column prop="detail" label="摘要" min-width="220" />
            </el-table>
          </div>
        </div>
      </div>
    </div>

    <el-dialog v-model="showNewWS" title="新建产物工作区（按服务/集群隔离）" width="560px">
      <el-form label-width="96px">
        <el-form-item label="工作区名称"><el-input v-model="wsForm.name" placeholder="例如：nginx-生产入口 / kafka-三节点" /></el-form-item>
        <el-form-item label="服务名称"><el-input v-model="wsForm.service" placeholder="任意服务名，如 nginx / kafka / keepalived / 自研服务" /></el-form-item>
        <el-form-item label="架构类型">
          <el-select v-model="wsForm.architecture" style="width:100%">
            <el-option label="单机 standalone" value="standalone" />
            <el-option label="集群 cluster" value="cluster" />
            <el-option label="自定义 custom" value="custom" />
          </el-select>
        </el-form-item>
        <el-form-item label="绑定模板">
          <el-select v-model="wsForm.template_id" clearable placeholder="可选：不绑定则由 AI 生成或手工编辑">
            <el-option v-for="t in templates" :key="t.id" :label="t.name" :value="t.id" />
          </el-select>
        </el-form-item>
        <el-form-item label="说明"><el-input v-model="wsForm.description" placeholder="拓扑、版本或业务要求" /></el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="showNewWS = false">取消</el-button>
        <el-button type="primary" @click="createWorkspace">创建</el-button>
      </template>
    </el-dialog>

    <el-dialog v-model="showTplEdit" :title="tplEdit.id ? '编辑自定义模板' : '新建自定义模板'" width="900px">
      <div class="op-row" style="margin-bottom:8px">
        <el-input v-model="tplEdit.name" size="small" style="width:200px" placeholder="模板名称" />
        <el-input v-model="tplEdit.service" size="small" style="width:140px" placeholder="服务名（任意）" />
        <el-select v-model="tplEdit.architecture" size="small" style="width:130px">
          <el-option label="standalone" value="standalone" />
          <el-option label="cluster" value="cluster" />
          <el-option label="custom" value="custom" />
        </el-select>
        <el-input v-model="tplEdit.description" size="small" style="width:260px" placeholder="模板说明" />
      </div>
      <el-tabs v-model="tplActiveFile" type="card" size="small">
        <el-tab-pane v-for="(_, k) in tplEdit.files" :key="k" :label="String(k).split('/').pop() || String(k)" :name="String(k)" />
      </el-tabs>
      <div class="op-row" style="margin-bottom:6px">
        <el-input v-model="tplNewFile" size="small" style="width:260px" placeholder="新增文件，如 roles/demo/templates/app.conf.j2" />
        <el-button size="small" @click="addTplFile">添加文件</el-button>
        <el-button v-if="tplActiveFile !== 'playbook.yml'" size="small" type="danger" plain @click="removeTplFile(tplActiveFile)">删除当前文件</el-button>
      </div>
      <textarea v-model="tplEdit.files[tplActiveFile]" class="mono" style="width:100%;height:260px;box-sizing:border-box;font-size:12px;line-height:1.5;padding:8px;border:1px solid #dcdfe6;border-radius:4px" />
      <el-divider>参数定义 JSON 与节点拓扑 JSON（可选）</el-divider>
      <div class="op-row" style="align-items:flex-start">
        <div style="flex:1;margin-right:8px">
          <div class="op-muted">参数定义：[{"key":"http_port","label":"端口","default":"8080","required":true}]</div>
          <textarea v-model="tplEdit.paramsText" class="mono" style="width:100%;height:120px;box-sizing:border-box;font-size:12px;padding:8px;border:1px solid #dcdfe6;border-radius:4px" />
        </div>
        <div style="flex:1">
          <div class="op-muted">节点定义：[{"ip":"172.28.68.10","group":"primary","role":"leader","vars":{"id":"1"}}]</div>
          <textarea v-model="tplEdit.nodesText" class="mono" style="width:100%;height:120px;box-sizing:border-box;font-size:12px;padding:8px;border:1px solid #dcdfe6;border-radius:4px" />
        </div>
      </div>
      <template #footer>
        <el-button @click="showTplEdit = false">取消</el-button>
        <el-button type="primary" @click="saveTpl">保存模板</el-button>
      </template>
    </el-dialog>

    <el-dialog v-model="cfgDialog" title="在线修改配置（diff → 推送 → reload → 探针）" width="760px">
      <el-input v-model="cfgDraft" type="textarea" :rows="14" class="mono" />
      <div class="op-row" style="margin-top:10px">
        <el-button type="primary" @click="pushConfig">生成 diff 并推送</el-button>
        <span class="op-muted">{{ cfgTarget?.instance_id }} · 当前 v{{ cfgTarget?.config_ver }}</span>
      </div>
      <pre v-if="cfgDiff" class="op-code" style="margin-top:10px">{{ cfgDiff }}</pre>
    </el-dialog>

    <el-dialog v-model="bundleDialog" :title="`应用部署包详情 · ${bundleDetail?.bundle_id}`" width="820px">
      <div class="op-muted">{{ bundleDetail?.adapt_info }}</div>
      <el-tabs v-if="bundleDetail?.files" v-model="bundleFile" type="card" size="small" style="margin-top:10px">
        <el-tab-pane v-for="(v, k) in bundleDetail.files" :key="k" :label="String(k).split('/').pop() || String(k)" :name="String(k)" />
      </el-tabs>
      <pre class="op-code" style="max-height:380px">{{ bundleDetail?.files?.[bundleFile] || '' }}</pre>
      <div class="op-row" style="margin-top:10px">
        <el-button type="primary" @click="reuseBundle">基于此包新建部署</el-button>
      </div>
    </el-dialog>

    <!-- 从产物工作区导入应用服务 -->
    <el-dialog v-model="importDialog" title="从产物工作区导入应用服务" width="760px">
      <div class="op-muted" style="margin-bottom:12px">
        仅登记服务档案并生成部署包，<b>不执行任何部署、启停或清理动作</b>，也不触碰目标机。启停命令与配置路径从产物 commands.sh / ports-and-paths.md 提取；导入后状态为「待核验」，请在列表点「状态」用 SSH 凭据核实。
      </div>
      <el-select v-model="importForm.workspace_id" style="width:100%" @change="fillImportFromWorkspace" placeholder="选择产物工作区">
        <el-option v-for="w in workspaces" :key="w.id" :label="`${w.name}（${w.service}）`" :value="w.id" />
      </el-select>
      <div v-if="importWS?.latest_plan" class="op-muted" style="margin:10px 0">
        来源产物：{{ Object.keys(importWS.latest_plan.files || {}).length }} 个文件 · 阶段 {{ importWS.latest_plan.stage }} · 门禁 {{ importWS.latest_plan.gate?.pass_all ? '通过' : '未全通过' }}
        <span v-if="importWS.last_task"> · 最近任务 {{ importWS.last_task.status }}（rc={{ importWS.last_task.exit_code }}, probe={{ importWS.last_task.probe_ok }}）</span>
      </div>
      <div class="op-row" style="margin-top:10px;gap:10px;flex-wrap:wrap">
        <el-input v-model="importForm.target" style="width:240px" placeholder="192.168.1.2"><template #prepend>目标 IP</template></el-input>
        <el-input v-model="importForm.name" style="width:200px" placeholder="nginx"><template #prepend>服务名</template></el-input>
        <el-input v-model="importForm.version" style="width:180px" placeholder="1.30.0"><template #prepend>版本</template></el-input>
        <el-input v-model="importForm.ports" style="width:160px" placeholder="80"><template #prepend>端口</template></el-input>
        <el-input v-model="importForm.mode" style="width:180px" placeholder="source"><template #prepend>形态</template></el-input>
        <el-input v-model="importForm.arch" style="width:180px" placeholder="x86_64"><template #prepend>架构</template></el-input>
        <el-input v-model="importForm.os" style="width:360px" placeholder="CentOS Linux 7 (Core)"><template #prepend>OS</template></el-input>
        <el-select v-model="importForm.status" style="width:180px">
          <el-option label="待核验" value="待核验" /><el-option label="运行中" value="运行中" /><el-option label="已停止" value="已停止" />
        </el-select>
        <el-input v-model="importForm.task_id" style="width:300px" placeholder="可留空"><template #prepend>部署任务</template></el-input>
      </div>
      <template #footer>
        <el-button @click="importDialog = false">取消</el-button>
        <el-button type="primary" :loading="importBusy" @click="submitImport">导入到应用服务列表</el-button>
      </template>
    </el-dialog>

    <!-- 服务 CMDB 档案 -->
    <el-dialog v-model="cmdbDialog" :title="`服务档案 · ${cmdbTarget?.instance_id}`" width="860px">
      <div v-if="cmdbTarget">
        <el-table :data="[
          { k: '服务名称 / 版本', v: `${cmdbTarget.name} ${cmdbTarget.version}` },
          { k: '目标服务器 IP', v: cmdbTarget.target },
          { k: '部署形态 / 架构 / OS', v: `${cmdbTarget.mode} · ${cmdbTarget.arch} · ${cmdbTarget.os}` },
          { k: '监听端口', v: cmdbTarget.ports },
          { k: '安装路径', v: cmdbTarget.install_path },
          { k: '日志路径', v: cmdbTarget.log_path },
          { k: '配置文件清单', v: cmdbTarget.config_files || '—' },
          { k: '部署任务 / 部署包', v: `${cmdbTarget.task_id || '—'} · ${cmdbTarget.bundle_id || '—'}` },
          { k: '当前状态 / 配置版本', v: `${cmdbTarget.status} · v${cmdbTarget.config_ver}` },
          { k: '最近操作', v: cmdbTarget.last_action ? `${ACTION_LABELS[cmdbTarget.last_action] || cmdbTarget.last_action} by ${cmdbTarget.last_action_by} @ ${cmdbTarget.last_action_at ? new Date(cmdbTarget.last_action_at).toLocaleString() : ''}` : '—' },
        ]" size="small" border>
          <el-table-column prop="k" label="档案项" width="190" />
          <el-table-column prop="v" label="值" />
        </el-table>
        <div style="margin-top:14px"><b>启停命令（单条服务管理命令，禁止 shell 元字符）</b></div>
        <div class="op-row" style="margin-top:8px;align-items:flex-start;gap:10px;flex-wrap:wrap">
          <el-input v-model="cmdbForm.start_cmd" style="width:400px" placeholder="启动命令"><template #prepend>启动</template></el-input>
          <el-input v-model="cmdbForm.stop_cmd" style="width:400px" placeholder="关闭命令"><template #prepend>关闭</template></el-input>
          <el-input v-model="cmdbForm.restart_cmd" style="width:400px" placeholder="重启命令"><template #prepend>重启</template></el-input>
          <el-input v-model="cmdbForm.status_cmd" style="width:400px" placeholder="状态检查命令"><template #prepend>状态</template></el-input>
          <el-input v-model="cmdbForm.config_path" style="width:400px" placeholder="主配置文件路径"><template #prepend>主配置</template></el-input>
          <el-input v-model="cmdbForm.config_files" style="width:400px" placeholder="逗号分隔的配置文件清单"><template #prepend>配置清单</template></el-input>
        </div>
        <div class="op-row" style="margin-top:10px">
          <el-button type="primary" @click="saveCmdb">保存档案</el-button>
          <el-button @click="rebuildCmds">从部署包重新提取</el-button>
          <span class="op-muted">命令经 Ansible command 模块执行（不经过 shell），执行时仍需输入凭据</span>
        </div>
        <pre v-if="cmdbTarget.last_action_output" class="op-code" style="margin-top:10px;max-height:180px">{{ cmdbTarget.last_action_output }}</pre>
      </div>
    </el-dialog>

    <!-- 启停操作：凭据 + 执行结果 -->
    <el-dialog v-model="actionDialog" :title="`${actionLabel}服务 · ${actionTarget?.name} @ ${actionTarget?.target}`" width="720px">
      <div class="op-muted" style="margin-bottom:10px">
        即将执行：<span class="mono">{{ actionCommand() || '（档案未记录该命令，请在详情中补录）' }}</span>
      </div>
      <div class="op-row" style="gap:10px;flex-wrap:wrap">
        <el-input v-model="actionCred.target" style="width:180px"><template #prepend>目标 IP</template></el-input>
        <el-input v-model.number="actionCred.port" style="width:130px"><template #prepend>端口</template></el-input>
        <el-input v-model="actionCred.user" style="width:170px"><template #prepend>用户名</template></el-input>
        <el-select v-model="actionCred.auth" style="width:120px">
          <el-option label="密码" value="password" /><el-option label="私钥" value="key" />
        </el-select>
      </div>
      <el-input v-if="actionCred.auth === 'password'" v-model="actionCred.password" type="password" show-password style="margin-top:10px" placeholder="SSH 密码（仅本次请求内存传递）" />
      <el-input v-else v-model="actionCred.private_key" type="textarea" :rows="4" class="mono" style="margin-top:10px" placeholder="SSH 私钥（仅本次请求内存传递）" />
      <div v-if="actionResult" style="margin-top:12px">
        <el-tag size="small" :type="actionResult.exit_code === 0 ? 'success' : 'danger'">
          rc={{ actionResult.exit_code }} · {{ actionResult.status }}
        </el-tag>
        <pre class="op-code" style="margin-top:8px;max-height:260px">{{ (actionResult.logs || []).join('\n') || actionResult.output }}</pre>
      </div>
      <template #footer>
        <el-button @click="actionDialog = false">关闭</el-button>
        <el-button type="primary" :loading="actionBusy" :disabled="!actionCommand()" @click="runAction">执行{{ actionLabel }}</el-button>
      </template>
    </el-dialog>
  </div>
</template>
