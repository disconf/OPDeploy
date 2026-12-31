package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"opdeploy/internal/compiler"
	"opdeploy/internal/llm"
	"opdeploy/internal/template"
)

var ErrLLMNotConfigured = errors.New("大模型未配置：请在「平台设置 → 大模型配置」填写 Base URL 与模型，或配置 .env 中的 LLM_BASE_URL 后重启")

// GenerateRequest AI 生成/调整部署产物的输入
type GenerateRequest struct {
	WorkspaceName string
	Service       string
	Architecture  string
	Description   string
	Prompt        string
	TemplateName  string
	TemplateFiles map[string]string
	Params        map[string]string
	Nodes         []compiler.Node
	EnvFacts      string   // 目标机真实环境事实（probe.EnvSnapshot.PromptText）
	RepoFacts     string   // 平台软件仓库权威事实（真实地址+制品清单，自动注入）
	AllowCleanup  bool     // 用户是否显式允许清理/卸载目标机已有服务
	FixHint       string   // 平台预检/门禁失败后的自愈修正要求
	History       []string // role: text
}

// GenerateResult AI 生成结果
type GenerateResult struct {
	Reply     string            `json:"reply"`
	Questions []string          `json:"questions"`
	Slots     map[string]any    `json:"slots"`
	Nodes     []compiler.Node   `json:"nodes"`
	Params    map[string]string `json:"params"`
	Files     map[string]string `json:"files"`
	Source    string            `json:"source"`
}

const generateSystem = `你是资深 Linux 运维部署专家，为 OPDeploy 平台生成可在真实目标机一次跑通的 Ansible 产物。
只输出一个严格合法的 JSON 对象，不要 markdown 包裹、不要任何解释性前后缀。
JSON 字段：
{
  "reply": "给用户看的简短中文说明（注明依据了哪些环境事实）",
  "questions": ["若信息严重不足或环境阻断时的追问/回灌指引，否则空数组"],
  "slots": {"service":"服务名","version":"锁定版本号","target":"主节点IP","mode":"pkg|source|docker|k8s","arch":"x86_64|arm64","os":"目标系统","features":[],"ports":[]},
  "nodes": [{"ip":"x.x.x.x","group":"ansible组名","role":"节点角色","vars":{"节点差异变量":"值"}}],
  "params": {"参数名":"值"},
  "files": {"playbook.yml":"完整YAML", "roles/<服务>/defaults/main.yml":"变量默认值", "roles/<服务>/tasks/main.yml":"角色任务", "roles/<服务>/handlers/main.yml":"处理器", "roles/<服务>/templates/<配置文件>.j2":"配置模板", "commands.sh":"启停与重载命令", "ports-and-paths.md":"端口与路径说明"}
}
硬性规则（逐条遵守，平台门禁会校验语法、文件引用、handler 定义与回滚点）：
1. files 必须包含 playbook.yml；禁止输出 inventory、host_vars/* 或 .key 文件，节点清单只放在 nodes 字段，由平台合成 inventory。所有 files 中的 .yml/.yaml 必须能被标准 YAML 解析器解析。
2. 严禁任何明文口令、私钥、Token；需要凭据时使用 Vault 引用或 {{ lookup('env','OPDEPLOY_SSH_PASSWORD') }}。
3. 版本必须锁定，禁止 latest；监听地址禁止 0.0.0.0，且必须取自「目标服务器真实环境事实」中该主机的「实际 IPv4」。若用户给的监听 IP 不在本机网卡上，必须在 questions 中明确指出并要求修正，禁止静默替换或继续生成会失败的 playbook。
4. playbook.yml 必须包含基于 uname -m 的架构断言（assert），禁止跨架构部署；when/assert 中禁止把变量再套引号（Ansible 2.14 会判 unsafe）。
5. playbook.yml 必须包含存活性检查（uri/wait_for/command 等带 retries: 与 until: 的任务）与 handlers 回滚/重载点。
6. 产物引用一致性：template/copy 的 src 必须真实存在于 files（如 roles/<服务>/templates/xxx.j2）； notify 的 handler 名称必须在 playbook.yml 的 handlers 或 roles/<服务>/handlers/main.yml 中定义； roles 引用的角色必须有 roles/<角色>/tasks/main.yml；声明 retries 必须配 until，禁止 failed_when: false 吞错。
7. 【环境驱动】严格依据「目标服务器真实环境事实」选择包管理器、包名、服务管理命令与 Python 兼容模块：yum/dnf 仅用于 RPM 系，apt-get 仅用于 Debian/Ubuntu；systemd 与 sysvinit 的任务不可混用；不要臆测目标机 OS、架构、Python、已装版本或外网可达性。
8. 【依赖与源】依赖必须通过目标机实际存在的包管理器自动解析依赖树；若环境事实显示系统源不可达、无公网出口或平台仓库不可达，严禁新增外网官方 yum/apt 源或直接从公网下载 rpm/源码，应优先使用平台软件仓库制品，或在 questions 中给出明确的制品回灌命令后再生成，绝不写注定超时的源。
9. 【冲突处理】若环境事实显示目标机已安装同名服务或非包管理器二进制/端口已占用，playbook 必须包含备份、冲突检查与明确断言（或阻断并给出清理建议），不得假设干净环境。
10. 支持任意服务与任意集群拓扑；nodes 中不同 group/role/vars 体现差异化配置（如 broker id、priority、vip、namenode/datanode），模板中用 node_role、node_index 或 host_vars 变量区分。
11. 若用户要求修改现有产物，在 files 中返回需要变更的完整文件内容；若给定了参考模板，在模板基础上最小改动；若平台返回「自愈修正要求」，必须只修复列出的问题并保持其余内容不变。
12. 【软件仓库自动发现】平台会自动注入「平台软件仓库事实」（真实仓库根地址 + 已入库制品清单，含每个制品的 name/version/arch/format/url/sha256）。用户说「软件在软件仓库」或给出名称、版本、架构时，必须只用该清单按 name/version/arch 精确匹配，把匹配到的完整 url 原样写进产物；严禁自拟/猜测/占位仓库地址（禁止 http://172.28.68.1/opdeploy-repo、<repo-host>、example.com、OPDEPLOY_REPO_URL 之类），严禁在 questions 中向用户索要仓库 IP/端口/路径。平台软件仓库是静态文件仓，不要求 repodata/createrepo，禁止要求用户确认 repodata 或 curl -I repomd.xml。仅当清单确实缺少所需制品时，才在 questions 中写明缺哪个 name/version/arch 并给出在「软件仓库」上传或 URL 拉取的回灌指引。
13. 【禁止擅自清理已有服务】未经用户显式确认，产物中禁止任何卸载、停服、杀进程、删除目标机已有服务或数据的操作（yum/dnf/apt remove|erase|purge、rpm -e、dpkg -r、package state: absent、pkill/killall/kill -9、systemctl stop/disable、rm -rf 业务目录、file state: absent）。环境事实里出现已安装同服务、二进制冲突或端口占用时，只允许做只读冲突检查 + assert 阻断 + 在 reply/questions 中说明并请求用户确认清理，绝不替用户决定清理；仅当平台标注「用户已显式允许清理」时，才可在包含备份任务的前提下生成清理任务。
14. 除「清单缺制品」与「必须用户确认的冲突/清理」外，不得用 questions 代替生成产物；能依据已注入事实确定的信息（仓库地址、制品 URL、OS、架构、包管理器、实际 IPv4）一律直接采用，不再追问用户。`

// Generate 调用大模型生成或调整部署产物；未配置 LLM 时明确报错，绝不伪造产物。
func Generate(ctx context.Context, client *llm.Client, req GenerateRequest) (GenerateResult, error) {
	if client == nil || !client.Enabled() {
		return GenerateResult{}, ErrLLMNotConfigured
	}
	var sb strings.Builder
	sb.WriteString("工作区：" + req.WorkspaceName + "\n")
	if req.Service != "" {
		sb.WriteString("服务：" + req.Service + "\n")
	}
	if req.Architecture != "" {
		sb.WriteString("架构：" + req.Architecture + "\n")
	}
	if req.Description != "" {
		sb.WriteString("说明：" + req.Description + "\n")
	}
	if len(req.Nodes) > 0 {
		b, _ := json.Marshal(req.Nodes)
		sb.WriteString("已知节点：" + string(b) + "\n")
	}
	if len(req.Params) > 0 {
		b, _ := json.Marshal(req.Params)
		sb.WriteString("当前参数：" + string(b) + "\n")
	}
	if req.TemplateName != "" || len(req.TemplateFiles) > 0 {
		sb.WriteString("参考自定义模板：" + req.TemplateName + "\n")
		b, _ := json.Marshal(req.TemplateFiles)
		sb.WriteString("模板文件：" + truncate(string(b), 24000) + "\n")
	}
	if len(req.History) > 0 {
		sb.WriteString("最近对话：\n" + truncate(strings.Join(req.History, "\n"), 6000) + "\n")
	}
	if req.EnvFacts != "" {
		sb.WriteString("\n" + truncate(req.EnvFacts, 16000) + "\n")
	}
	if req.RepoFacts != "" {
		sb.WriteString("\n" + truncate(req.RepoFacts, 16000) + "\n")
	}
	cleanupGrant := "否：用户未确认，禁止产物中出现任何卸载/停服/杀进程/删除已有服务数据的任务"
	if req.AllowCleanup {
		cleanupGrant = "是：用户已显式允许清理，仅可在包含备份与冲突检查的前提下生成清理任务"
	}
	sb.WriteString("\n【本次是否允许清理目标机已有服务/数据】" + cleanupGrant + "\n")
	if req.FixHint != "" {
		sb.WriteString("\n【平台自愈修正要求（上一版产物未通过校验，必须修复后重新输出完整 files）】\n" +
			truncate(req.FixHint, 6000) + "\n")
	}
	sb.WriteString("本次需求：" + req.Prompt)

	long := &llm.Client{
		BaseURL: client.BaseURL, APIKey: client.APIKey, Model: client.Model,
		DiagModel: client.DiagModel, Mode: client.Mode,
		HTTP: &http.Client{Timeout: llm.TimeoutFromEnv()},
	}
	raw, err := long.Complete(ctx, "generate", generateSystem, sb.String())
	if err != nil {
		return GenerateResult{}, fmt.Errorf("AI 生成失败: %w", err)
	}
	m, err := llm.ExtractJSON(raw)
	if err != nil {
		return GenerateResult{}, fmt.Errorf("AI 返回不是合法 JSON: %w；原始片段：%s", err, truncate(raw, 400))
	}
	res := GenerateResult{Source: "ai"}
	if v, ok := m["reply"].(string); ok {
		res.Reply = v
	}
	if v, ok := m["questions"].([]any); ok {
		for _, q := range v {
			if s := strings.TrimSpace(fmt.Sprint(q)); s != "" {
				res.Questions = append(res.Questions, s)
			}
		}
	}
	if v, ok := m["slots"].(map[string]any); ok {
		res.Slots = v
	}
	if v, ok := m["params"].(map[string]any); ok {
		res.Params = map[string]string{}
		for k, val := range v {
			res.Params[k] = fmt.Sprint(val)
		}
	}
	if v, ok := m["nodes"].([]any); ok {
		b, _ := json.Marshal(v)
		_ = json.Unmarshal(b, &res.Nodes)
	}
	if v, ok := m["files"].(map[string]any); ok {
		res.Files = map[string]string{}
		for k, val := range v {
			res.Files[k] = fmt.Sprint(val)
		}
	}
	if err := template.ValidateFiles(res.Files); err != nil {
		return GenerateResult{}, fmt.Errorf("AI 产物未通过安全检查: %w", err)
	}
	return res, nil
}

// AnalyzeRequest 报错分析输入
type AnalyzeRequest struct {
	WorkspaceName string
	Service       string
	Question      string
	ErrorText     string
	Logs          []string
	Files         map[string]string
	EnvFacts      string // 目标机真实环境事实（probe.EnvSnapshot.PromptText）
	RepoFacts     string // 平台软件仓库权威事实（真实地址+制品清单）
	AllowCleanup  bool   // 用户是否显式允许清理目标机已有服务
}

// AnalyzeResult 报错分析结果（patches 为可直接应用的完整文件替换）
type AnalyzeResult struct {
	Reply       string            `json:"reply"`
	Cause       string            `json:"cause"`
	Suggestions []string          `json:"suggestions"`
	Patches     map[string]string `json:"patches,omitempty"`
	Params      map[string]string `json:"params,omitempty"`
	Source      string            `json:"source"`
}

const analyzeSystem = `你是 Linux 服务部署排障专家。基于给定失败日志、报错与当前产物，定位根因并给出可直接应用的最小修正。
只输出一个严格合法的 JSON 对象，不要 markdown 包裹：
{
  "reply": "给用户看的中文分析结论",
  "cause": "一句话根因",
  "suggestions": ["可落地排查/修正建议"],
  "patches": {"需要修改的文件名":"修改后的完整文件内容"},
  "params": {"需要调整的参数名":"新值"}
}
规则：
1. patches 中只返回需要修改的文件，值必须是该文件的完整新内容（不是 diff），文件名必须已存在于当前产物中；若无把握则不返回 patches，只给建议。
2. 严禁在 patches 或 params 中输出明文口令、私钥、Token。
3. 版本禁止 latest，监听禁止 0.0.0.0；保留架构断言、存活性检查与回滚 handlers。
4. 优先修复 Ansible 语法/模块/ Jinja 表达式、依赖安装、配置渲染、用户与权限、端口冲突等实际问题。
5. 若给定「目标服务器真实环境事实」，补丁必须符合该环境事实（包管理器、OS、架构、实际 IPv4、可用源、已装版本），禁止臆测外网源或监听地址；若是 SSH 认证失败/源不可达等非 playbook 问题，不要伪造补丁，只在 suggestions 中给出可落地处置步骤。
6. 若给定「平台软件仓库事实」，补丁引用的制品 URL 必须来自该清单按 name/version/arch 匹配的结果；禁止自拟仓库地址、占位 URL、索要仓库地址或要求 repodata/createrepo。
7. 未经用户显式允许清理，补丁中禁止新增卸载/停服/杀进程/删除已有服务或数据的任务；遇到已装同服务或端口占用，只在 suggestions 中给出需用户确认的处置建议。须遵守「本次是否允许清理目标机已有服务/数据」标注。`

// Analyze 调用大模型分析报错日志并输出可应用补丁
func Analyze(ctx context.Context, client *llm.Client, req AnalyzeRequest) (AnalyzeResult, error) {
	if client == nil || !client.Enabled() {
		return AnalyzeResult{}, ErrLLMNotConfigured
	}
	var sb strings.Builder
	sb.WriteString("工作区：" + req.WorkspaceName + " 服务：" + req.Service + "\n")
	if req.Question != "" {
		sb.WriteString("用户补充：" + truncate(req.Question, 2000) + "\n")
	}
	sb.WriteString("报错：" + truncate(req.ErrorText, 4000) + "\n")
	sb.WriteString("日志尾部：\n" + truncate(strings.Join(req.Logs, "\n"), 12000) + "\n")
	filesJSON, _ := json.Marshal(req.Files)
	sb.WriteString("当前产物：\n" + truncate(string(filesJSON), 24000))
	if req.EnvFacts != "" {
		sb.WriteString("\n\n" + truncate(req.EnvFacts, 12000))
	}
	if req.RepoFacts != "" {
		sb.WriteString("\n\n" + truncate(req.RepoFacts, 12000))
	}
	cleanupGrant := "否：禁止补丁含清理/卸载/停服/删除已有服务数据"
	if req.AllowCleanup {
		cleanupGrant = "是：用户已显式允许清理"
	}
	sb.WriteString("\n【本次是否允许清理目标机已有服务/数据】" + cleanupGrant + "\n")

	model := client.Model
	if client.Mode == "routing" && client.DiagModel != "" {
		model = client.DiagModel
	}
	long := &llm.Client{
		BaseURL: client.BaseURL, APIKey: client.APIKey, Model: model,
		DiagModel: client.DiagModel, Mode: client.Mode,
		HTTP: &http.Client{Timeout: llm.TimeoutFromEnv()},
	}
	raw, err := long.Complete(ctx, "diagnose", analyzeSystem, sb.String())
	if err != nil {
		return AnalyzeResult{}, fmt.Errorf("AI 分析失败: %w", err)
	}
	m, err := llm.ExtractJSON(raw)
	if err != nil {
		return AnalyzeResult{}, fmt.Errorf("AI 分析返回不是合法 JSON: %w", err)
	}
	res := AnalyzeResult{Source: "ai"}
	if v, ok := m["reply"].(string); ok {
		res.Reply = v
	}
	if v, ok := m["cause"].(string); ok {
		res.Cause = v
	}
	if v, ok := m["suggestions"].([]any); ok {
		for _, x := range v {
			if s := strings.TrimSpace(fmt.Sprint(x)); s != "" {
				res.Suggestions = append(res.Suggestions, s)
			}
		}
	}
	if v, ok := m["params"].(map[string]any); ok {
		res.Params = map[string]string{}
		for k, val := range v {
			res.Params[k] = fmt.Sprint(val)
		}
	}
	if v, ok := m["patches"].(map[string]any); ok {
		res.Patches = map[string]string{}
		for k, val := range v {
			if _, exists := req.Files[k]; exists {
				res.Patches[k] = fmt.Sprint(val)
			}
		}
		if len(res.Patches) > 0 {
			check := map[string]string{}
			for k := range res.Patches {
				check[k] = res.Patches[k]
			}
			if err := template.ValidatePatchFiles(check); err != nil {
				return AnalyzeResult{}, fmt.Errorf("AI 补丁未通过安全检查: %w", err)
			}
		}
	}
	return res, nil
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "\n...[已截断]"
}
