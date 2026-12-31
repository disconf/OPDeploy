package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"opdeploy/internal/agent"
	"opdeploy/internal/compiler"
)

// Cred 仅用于本次只读探测，密码不落库、不进对话/产物/日志。
type Cred struct {
	Target     string `json:"target"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
}

type InstalledPkg struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Managed string `json:"managed_by,omitempty"` // rpm | dpkg | binary
}

// HostEnv 单台目标机的真实环境事实（只读采集，不修改系统配置/包）
type HostEnv struct {
	IP              string         `json:"ip"`
	Reachable       bool           `json:"reachable"`
	// FactsParsed 标记是否真正解析到了环境事实。false 时所有 bool 字段都是零值，
	// 不得据此生成「无公网出口 / 平台仓库不可达」等结论，也不得写入 AI 约束。
	FactsParsed     bool           `json:"facts_parsed"`
	Error           string         `json:"error,omitempty"`
	OSFamily        string         `json:"os_family,omitempty"`
	OS              string         `json:"os,omitempty"`
	OSVersion       string         `json:"os_version,omitempty"`
	Kernel          string         `json:"kernel,omitempty"`
	Arch            string         `json:"arch,omitempty"`
	PythonVersion   string         `json:"python_version,omitempty"`
	PkgMgr          string         `json:"pkg_mgr,omitempty"` // yum | dnf | apt-get | apk | zypper
	ServiceMgr      string         `json:"service_mgr,omitempty"`
	SELinux         string         `json:"selinux,omitempty"`
	Firewall        string         `json:"firewall,omitempty"`
	IPv4            []string       `json:"ipv4,omitempty"`
	DefaultIP       string         `json:"default_ip,omitempty"`
	ServiceInstalled []InstalledPkg `json:"service_installed,omitempty"`
	YumRepos        []string       `json:"yum_repos,omitempty"`
	RepoOK          bool           `json:"repo_ok"`
	RepoError       string         `json:"repo_error,omitempty"`
	IPv4Only        bool           `json:"ipv4_only"`
	PlatformRepoOK  bool           `json:"platform_repo_ok"`
	OutboundOK      bool           `json:"outbound_ok"`
	ListeningPorts  []string       `json:"listening_ports,omitempty"`
	DiskFree        string         `json:"disk_free,omitempty"`
	MemTotal        string         `json:"mem_total,omitempty"`
	Warnings        []string       `json:"warnings,omitempty"`
}

// rawHostEnv 承载 Ansible 输出的原始文本字段，供 Go 端结构化解析；不对外暴露。
type rawHostEnv struct {
	HostEnv
	InstalledRaw string `json:"installed_raw"`
	RepoRaw      string `json:"repo_raw"`
}

type EnvSnapshot struct {
	CollectedAt time.Time `json:"collected_at"`
	Service     string    `json:"service,omitempty"`
	RepoBaseURL string    `json:"repo_base_url,omitempty"`
	Hosts       []HostEnv `json:"hosts"`
}

var marker = "OPDEPLOY_PROBE_JSON:"

var reSafeName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// Run 通过 Ansible 只读采集所有目标节点的环境事实。
// 复用平台统一 inventory 与密码环境变量注入，不生成任何改动目标机的任务。
func Run(ctx context.Context, nodes []compiler.Node, service, repoBaseURL string, cred Cred) (EnvSnapshot, error) {
	snap := EnvSnapshot{
		CollectedAt: time.Now().UTC(),
		Service:     service,
		RepoBaseURL: repoBaseURL,
		Hosts:       []HostEnv{},
	}
	ips := compiler.NodeList(nodes, agent.Slots{Target: cred.Target})
	if len(ips) == 0 {
		return snap, errors.New("请先填写目标服务器 IP 或在工作区定义节点")
	}
	bin := os.Getenv("OPDEPLOY_ANSIBLE_BIN")
	if bin == "" {
		var err error
		bin, err = exec.LookPath("ansible-playbook")
		if err != nil {
			return snap, errors.New("未检测到 ansible-playbook：无法采集目标机环境，须在 Linux / WSL2 控制端运行")
		}
	}
	tmp, err := os.MkdirTemp("", "opdeploy-probe-*")
	if err != nil {
		return snap, err
	}
	defer os.RemoveAll(tmp)

	user, port := cred.User, cred.Port
	if user == "" {
		user = "root"
	}
	if port <= 0 {
		port = 22
	}
	passwordEnv := cred.Password != ""
	var keyFile string
	if !passwordEnv && cred.PrivateKey != "" {
		keyFile = filepath.Join(tmp, ".ssh_key")
		if err := os.WriteFile(keyFile, []byte(cred.PrivateKey), 0o600); err != nil {
			return snap, err
		}
	}
	inv, hostVars := compiler.BuildInventory(nodes, agent.Slots{Target: cred.Target}, user, port, passwordEnv, keyFile)
	files := map[string]string{"inventory": inv, "probe.yml": buildPlaybook(service, repoBaseURL)}
	for k, v := range hostVars {
		files[k] = v
	}
	for name, content := range files {
		p := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return snap, err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return snap, err
		}
	}
	cmd := exec.CommandContext(ctx, bin, "-i", "inventory", "probe.yml")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "ANSIBLE_FORCE_COLOR=0", "ANSIBLE_HOST_KEY_CHECKING=False")
	if passwordEnv {
		cmd.Env = append(cmd.Env, "OPDEPLOY_SSH_PASSWORD="+cred.Password)
	}
	out, _ := cmd.CombinedOutput()
	raw := string(out)
	byIP := parseOutput(raw)
	for _, ip := range ips {
		r, ok := byIP[ip]
		if !ok {
			// 探测剧本跑成功（RECAP failed=0）但事实未解析时，绝不能把 RECAP 文本当错误，
			// 更不能把主机判成 unreachable 去阻断后续部署。
			if recapSuccess(raw, ip) {
				r = rawHostEnv{HostEnv: HostEnv{
					IP: ip, Reachable: true, FactsParsed: false,
					Error: "探测剧本执行成功，但控制端未能解析环境事实（stdout callback 不兼容）；本次不采信任何源/网络可达性结论",
				}}
			} else {
				r = rawHostEnv{HostEnv: HostEnv{IP: ip, Reachable: false, Error: firstUnreachable(raw, ip)}}
			}
		}
		h := r.HostEnv
		normalize(&h, service, repoBaseURL, r.InstalledRaw, r.RepoRaw)
		snap.Hosts = append(snap.Hosts, h)
	}
	return snap, nil
}

// parseOutput 同时兼容 json stdout callback 与默认文本 callback。
func parseOutput(raw string) map[string]rawHostEnv {
	out := map[string]rawHostEnv{}
	var cb struct {
		Plays []struct {
			Tasks []struct {
				Task struct{ Name string } `json:"task"`
				Hosts map[string]struct {
					Msg string `json:"msg"`
				} `json:"hosts"`
			} `json:"tasks"`
		} `json:"plays"`
	}
	if json.Unmarshal([]byte(raw), &cb) == nil && len(cb.Plays) > 0 {
		for _, pl := range cb.Plays {
			for _, tk := range pl.Tasks {
				for ip, h := range tk.Hosts {
					if env, ok := parseMarker(h.Msg); ok {
						env.IP = ip
						env.Reachable = true
						env.FactsParsed = true
						out[ip] = env
					}
				}
			}
		}
		return out
	}
	// 文本 callback：debug.msg 是 JSON 字符串，marker 后的 JSON 被转义成
	// "OPDEPLOY_PROBE_JSON:{\"ip\": ...}"，必须先 Unquote 再解析。
	for pos := 0; pos < len(raw); {
		i := strings.Index(raw[pos:], marker)
		if i < 0 {
			break
		}
		start := pos + i + len(marker)
		if env, ok := parseEscapedMarker(raw, start); ok {
			env.Reachable = true
			env.FactsParsed = true
			out[env.IP] = env
			pos = start + 1
			continue
		}
		// 兼容未转义的原始 JSON（花括号平衡扫描，容忍折行与缩进）
		if end, ok := scanJSONObject(raw, start); ok {
			var env rawHostEnv
			if json.Unmarshal([]byte(raw[start:end]), &env) == nil && env.IP != "" {
				env.Reachable = true
				env.FactsParsed = true
				out[env.IP] = env
			}
		}
		pos = start + 1
	}
	return out
}

// parseEscapedMarker 解析文本 callback 中被包在 JSON 字符串里的 marker 载荷。
func parseEscapedMarker(s string, start int) (rawHostEnv, bool) {
	var b strings.Builder
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' {
			b.WriteByte(c) // 保留转义符，交给 strconv.Unquote 还原
			escaped = true
			continue
		}
		if c == '"' {
			break
		}
		b.WriteByte(c)
	}
	payload := b.String()
	if payload == "" {
		return rawHostEnv{}, false
	}
	unq, err := strconv.Unquote(`"` + payload + `"`)
	if err != nil {
		return rawHostEnv{}, false
	}
	var env rawHostEnv
	if err := json.Unmarshal([]byte(unq), &env); err != nil || env.IP == "" {
		return rawHostEnv{}, false
	}
	return env, true
}

// recapSuccess 判断探测剧本是否真的跑完了（RECAP 该主机 failed=0 / unreachable=0）。
func recapSuccess(raw, ip string) bool {
	if strings.Contains(raw, "UNREACHABLE!") || strings.Contains(raw, "FAILED!") {
		return false
	}
	for _, line := range strings.Split(raw, "\n") {
		if strings.Contains(line, ip) && strings.Contains(line, "ok=") {
			return strings.Contains(line, "failed=0") && strings.Contains(line, "unreachable=0")
		}
	}
	return false
}

func parseMarker(s string) (rawHostEnv, bool) {
	i := strings.Index(s, marker)
	if i < 0 {
		return rawHostEnv{}, false
	}
	start := i + len(marker)
	end, ok := scanJSONObject(s, start)
	if !ok {
		return rawHostEnv{}, false
	}
	var env rawHostEnv
	if err := json.Unmarshal([]byte(s[start:end]), &env); err != nil {
		return rawHostEnv{}, false
	}
	return env, true
}

func scanJSONObject(s string, start int) (int, bool) {
	depth, inStr, esc := 0, false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}

func firstUnreachable(raw, ip string) string {
	for _, line := range strings.Split(raw, "\n") {
		if strings.Contains(line, ip) && (strings.Contains(line, "UNREACHABLE") || strings.Contains(line, "Permission denied")) {
			return strings.TrimSpace(line)
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		if strings.Contains(line, "Permission denied") || strings.Contains(line, "UNREACHABLE") {
			return strings.TrimSpace(line)
		}
	}
	if strings.TrimSpace(raw) != "" {
		lines := strings.Split(strings.TrimSpace(raw), "\n")
		if len(lines) > 3 {
			lines = lines[len(lines)-3:]
		}
		return strings.Join(lines, " | ")
	}
	return "未收到该主机的探测结果"
}

func normalize(h *HostEnv, service, repoBaseURL, installedRaw, repoRaw string) {
	if h.Arch == "" {
		h.Arch = "unknown"
	}
	if strings.TrimSpace(installedRaw) != "" {
		lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(installedRaw), " ;; ", "\n"), "\n")
		parts := strings.SplitN(strings.TrimSpace(lines[0]), "|", 2)
		if len(parts) == 2 && parts[0] != "" && parts[0] != "unknown" {
			ver := strings.TrimSpace(parts[0])
			if len(lines) > 1 && parts[1] == "binary" {
				ver += " (" + strings.TrimSpace(lines[1]) + ")"
			}
			h.ServiceInstalled = append(h.ServiceInstalled, InstalledPkg{
				Name: service, Version: ver, Managed: strings.TrimSpace(parts[1]),
			})
		}
	}
	if strings.TrimSpace(repoRaw) != "" {
		lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(repoRaw), " ;; ", "\n"), "\n")
		exit := ""
		var errLines []string
		for _, line := range lines {
			if strings.HasPrefix(line, "EXIT:") {
				exit = strings.TrimSpace(strings.TrimPrefix(line, "EXIT:"))
			} else if strings.TrimSpace(line) != "" {
				errLines = append(errLines, strings.TrimSpace(line))
			}
		}
		h.RepoOK = exit == "0"
		if !h.RepoOK {
			h.RepoError = oneLine(strings.Join(errLines, " | "), 600)
		}
	}
	if h.RepoError != "" {
		low := strings.ToLower(h.RepoError)
		h.RepoOK = false
		if strings.Contains(low, "timed out") || strings.Contains(low, "no more mirrors") || strings.Contains(low, "failed connect") || strings.Contains(low, "could not resolve") {
			h.Warnings = append(h.Warnings, "系统软件源不可达或超时：AI 生成时禁止新增依赖外网yum/apt源，优先使用平台软件仓库回灌制品或仅用现有可用源")
		}
		if strings.Contains(low, "cannot assign requested address") || strings.Contains(low, "2a05:") || strings.Contains(h.RepoError, "::") {
			h.Warnings = append(h.Warnings, "检测到 IPv6 解析/连接失败：yum 需设置 ip_resolve=4 或修正 DNS 后再访问官方源")
		}
	}
	if !h.IPv4Only && h.RepoError != "" {
		h.Warnings = append(h.Warnings, "yum.conf 未设置 ip_resolve=4，外网源在无 IPv6 出口环境易失败")
	}
	// 只有真正解析到环境事实时，bool 零值才代表「探测结论为 false」；
	// 否则零值只是「没采到」，绝不能据此生成误导性的网络告警。
	if h.FactsParsed {
		if !h.PlatformRepoOK && repoBaseURL != "" {
			h.Warnings = append(h.Warnings, "目标机无法访问平台软件仓库 "+repoBaseURL+"：需先打通网络或改为手工上传制品")
		}
		if !h.OutboundOK {
			h.Warnings = append(h.Warnings, "目标机无公网出口：禁止在 playbook 中直接下载公网包/源码，须使用平台软件仓库")
		}
	} else if h.Reachable {
		h.Warnings = append(h.Warnings, "环境事实未解析：本次不采信任何网络/源/公网可达性结论，请重新采集环境后再让 AI 生成 playbook")
	}
	for _, p := range h.ServiceInstalled {
		if p.Managed == "binary" {
			h.Warnings = append(h.Warnings, fmt.Sprintf("已存在非包管理器安装的 %s %s（可能占用端口/二进制路径）：部署前须备份或清理冲突，禁止假定干净环境", p.Name, p.Version))
		}
	}
	if h.SELinux == "Enforcing" {
		h.Warnings = append(h.Warnings, "SELinux 为 Enforcing：涉及非标准端口/目录时需配置策略或放通")
	}
	if h.Firewall == "active" {
		h.Warnings = append(h.Warnings, "firewalld 处于 active：服务端口需 firewalld 放通才能被外部访问")
	}
}

// PromptText 将真实环境事实压缩为 AI 可直接消费的中文约束清单。
func (s *EnvSnapshot) PromptText() string {
	if s == nil || len(s.Hosts) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("===== 目标服务器真实环境事实（由 Ansible 只读采集，必须严格遵守，禁止臆测）=====\n")
	for _, h := range s.Hosts {
		sb.WriteString(fmt.Sprintf("- 主机 %s：可达=%v", h.IP, h.Reachable))
		if !h.Reachable {
			sb.WriteString("；错误=" + oneLine(h.Error, 240))
			sb.WriteString("\n")
			continue
		}
		if !h.FactsParsed {
			sb.WriteString("；环境事实未解析：本次不采信任何 OS/架构/包管理器/源/网络可达性结论，须重新采集环境或向用户追问，禁止把零值当成「不可达」\n")
			for _, w := range h.Warnings {
				sb.WriteString("  ⚠ " + w + "\n")
			}
			continue
		}
		osLabel := strings.TrimSpace(h.OS)
		if h.OSVersion != "" {
			osLabel += " " + h.OSVersion
		}
		sb.WriteString(fmt.Sprintf("；OS=%s(%s)；架构=%s；包管理器=%s；Python=%s；服务管理=%s；SELinux=%s；firewalld=%s\n",
			na(osLabel), na(h.OSFamily), na(h.Arch), na(h.PkgMgr), na(h.PythonVersion), na(h.ServiceMgr), na(h.SELinux), na(h.Firewall)))
		sb.WriteString(fmt.Sprintf("  实际 IPv4=%v（监听地址必须取自此列表）；平台仓库可达=%v；公网出口=%v；磁盘=%s；内存=%s\n",
			h.IPv4, h.PlatformRepoOK, h.OutboundOK, na(h.DiskFree), na(h.MemTotal)))
		if len(h.ServiceInstalled) > 0 {
			var items []string
			for _, p := range h.ServiceInstalled {
				items = append(items, fmt.Sprintf("%s %s(%s)", p.Name, p.Version, na(p.Managed)))
			}
			sb.WriteString("  已安装同服务/二进制：" + strings.Join(items, "；") + "\n")
		}
		if len(h.YumRepos) > 0 {
			sb.WriteString("  现有 yum 源：" + strings.Join(h.YumRepos, ",") + "\n")
		}
		sb.WriteString(fmt.Sprintf("  系统源 repolist=%v", h.RepoOK))
		if h.RepoError != "" {
			sb.WriteString("，错误=" + oneLine(h.RepoError, 300))
		}
		sb.WriteString("\n")
		if len(h.ListeningPorts) > 0 {
			sb.WriteString("  已监听端口：" + strings.Join(h.ListeningPorts, ",") + "\n")
		}
		for _, w := range h.Warnings {
			sb.WriteString("  ⚠ " + w + "\n")
		}
	}
	sb.WriteString("===== 环境驱动硬性约束 =====\n")
	sb.WriteString("1. 包管理器、包名、服务管理命令、Python 兼容性必须匹配上述采集事实；禁止在 Debian/Ubuntu 写 yum，禁止在 CentOS 7 写 dnf 或 apt。\n")
	sb.WriteString("2. 监听地址必须属于「实际 IPv4」；用户给定 IP 不在其中时，须在 playbook 中阻断并明确告知，禁止静默改用其他 IP。\n")
	sb.WriteString("3. 仅在环境事实已解析时才采信上述布尔值；系统源不可达、公网出口=False 或平台仓库可达=False 时，禁止新增外网 yum/apt 官方源或直接从公网下载；应优先引用平台软件仓库，或明确追问让您回灌制品，绝不伪造成功。\n")
	sb.WriteString("4. 已存在同服务/二进制或端口占用时，playbook 必须包含备份、冲突检查与明确断言，不得直接覆盖。\n")
	sb.WriteString("5. 所有命令须兼容目标机 Python 版本与 Ansible Core 2.14；when/assert 中禁止把变量再套引号（避免 unsafe 判错）。\n")
	return sb.String()
}

func na(s string) string {
	if strings.TrimSpace(s) == "" {
		return "未知"
	}
	return s
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// buildPlaybook 生成纯信息采集 playbook：所有命令只读、带 timeout、ignore_errors，不装包不改配置。
func buildPlaybook(service, repoBaseURL string) string {
	svc := "none"
	if reSafeName.MatchString(service) {
		svc = service
	}
	repo := ""
	if strings.HasPrefix(repoBaseURL, "http://") || strings.HasPrefix(repoBaseURL, "https://") {
		repo = repoBaseURL
	}
	return fmt.Sprintf(`---
- name: OPDeploy 只读环境采集
  hosts: all
  gather_facts: true
  become: true
  tasks:
    - name: 采集 CPU 架构
      command: uname -m
      register: p_arch
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集发行版信息
      shell: '. /etc/os-release 2>/dev/null; printf "%%s|%%s|%%s" "$ID" "$VERSION_ID" "$PRETTY_NAME"'
      register: p_os
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集内核版本
      command: uname -r
      register: p_kernel
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集包管理器
      shell: 'for c in dnf yum apt-get apk zypper; do command -v "$c" 2>/dev/null && break; done'
      register: p_pkg
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集 Python 版本
      shell: 'if command -v python3 >/dev/null 2>&1; then python3 --version 2>&1; else python --version 2>&1; fi'
      register: p_py
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集服务管理器
      shell: 'ps -p 1 -o comm= 2>/dev/null || echo unknown'
      register: p_svcmgr
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集 SELinux 状态
      shell: 'getenforce 2>/dev/null || echo disabled'
      register: p_selinux
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集 firewalld 状态
      shell: 'systemctl is-active firewalld 2>/dev/null || echo inactive'
      register: p_firewall
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集本机 IPv4 地址
      shell: "ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | sort -u | tr '\n' ',' | sed 's/,$//'"
      register: p_ipv4
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集已安装目标服务及版本
      shell: |
        s="%s"
        rpm -q "$s" --qf '%%{VERSION}-%%{RELEASE}|rpm\n' 2>/dev/null ||
        dpkg-query -W -f='${Version}|dpkg\n' "$s" 2>/dev/null ||
        (bin="$(command -v "$s" 2>/dev/null)" && [ -n "$bin" ] && printf 'unknown|binary\n' && "$s" -v 2>&1 | head -1) ||
        true
      register: p_installed
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集现有 yum 源名称
      shell: "grep -h '^\\[' /etc/yum.repos.d/*.repo 2>/dev/null | tr -d '[]' | head -30 | tr '\n' ',' | sed 's/,$//'"
      register: p_repos
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集 yum IPv4 解析偏好
      shell: "grep -qE '^ip_resolve[[:space:]]*=[[:space:]]*4' /etc/yum.conf 2>/dev/null && echo yes || echo no"
      register: p_ipv4only
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 探测系统软件源可用性（限时 12 秒）
      shell: |
        if command -v yum >/dev/null 2>&1; then
          out="$(timeout 12 yum repolist 2>&1)"; rc=$?
        elif command -v apt-get >/dev/null 2>&1; then
          out="$(timeout 12 apt-cache policy 2>&1)"; rc=$?
        else
          out="no pkg manager"; rc=1
        fi
        printf '%%s\nEXIT:%%s' "$(printf '%%s' "$out" | tail -12)" "$rc"
      register: p_repo_state
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 探测平台软件仓库可达性
      shell: 'timeout 6 curl -sS -o /dev/null -w "%%{http_code}" --connect-timeout 3 --max-time 5 "%s" 2>&1 || echo unreachable'
      register: p_platform_repo
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 探测公网出口
      shell: 'timeout 5 curl -sS -o /dev/null -w "%%{http_code}" --connect-timeout 2 --max-time 4 https://www.baidu.com 2>&1 || echo unreachable'
      register: p_outbound
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集已监听端口
      shell: "ss -lntp 2>/dev/null | awk 'NR>1{print $4}' | head -40 | tr '\n' ',' | sed 's/,$//'"
      register: p_ports
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 采集磁盘与内存
      shell: "df -h / 2>/dev/null | tail -1 | awk '{print $4}'; free -m 2>/dev/null | awk 'NR==2{print $2\"MB\"}'"
      register: p_res
      changed_when: false
      check_mode: false
      ignore_errors: true

    - name: 汇总环境事实供控制端解析
      set_fact:
        opdeploy_probe:
          ip: "{{ inventory_hostname }}"
          os_family: "{{ ansible_os_family | default('') }}"
          os: "{{ (p_os.stdout | default('')).split('|')[2] | default('') }}"
          os_version: "{{ (p_os.stdout | default('')).split('|')[1] | default('') }}"
          kernel: "{{ p_kernel.stdout | default('') }}"
          arch: "{{ p_arch.stdout | default('') }}"
          python_version: "{{ p_py.stdout | default('') }}"
          pkg_mgr: "{{ (p_pkg.stdout | default('')).split('/')[-1] | default('') }}"
          service_mgr: "{{ p_svcmgr.stdout | default('') }}"
          selinux: "{{ p_selinux.stdout | default('') }}"
          firewall: "{{ p_firewall.stdout | default('') }}"
          ipv4: "{{ (p_ipv4.stdout | default('')).split(',') | select('ne', '') | list | to_json | from_json }}"
          default_ip: "{{ (p_ipv4.stdout | default('')).split(',')[0] | default('') }}"
          installed_raw: "{{ (p_installed.stdout_lines | default([])) | join(' ;; ') }}"
          yum_repos: "{{ (p_repos.stdout | default('')).split(',') | select('ne', '') | list | to_json | from_json }}"
          ipv4_only: "{{ (p_ipv4only.stdout | default('') == 'yes') | to_json | from_json }}"
          repo_raw: "{{ (p_repo_state.stdout_lines | default([])) | join(' ;; ') }}"
          platform_repo_ok: "{{ (p_platform_repo.stdout | default('') in ['200', '301', '302', '401', '403']) | to_json | from_json }}"
          outbound_ok: "{{ (p_outbound.stdout | default('') in ['200', '301', '302', '401', '403']) | to_json | from_json }}"
          listening_ports: "{{ (p_ports.stdout | default('')).split(',') | select('ne', '') | list | to_json | from_json }}"
          disk_free: "{{ (p_res.stdout_lines | default([]))[0] | default('') }}"
          mem_total: "{{ (p_res.stdout_lines | default([]))[1] | default('') }}"

    - name: 输出环境事实
      debug:
        msg: "OPDEPLOY_PROBE_JSON:{{ opdeploy_probe | to_json }}"
`, svc, repo)
}
