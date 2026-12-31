package compiler

import (
	"fmt"
	"regexp"
	"strings"

	"opdeploy/internal/agent"
)

// Node 通用部署节点：IP、Ansible 分组、角色与节点级差异参数。
// 集群拓扑由用户或 AI 描述，平台只负责合成 inventory/host_vars，不预置任何服务模板。
type Node struct {
	IP    string            `json:"ip"`
	Group string            `json:"group,omitempty"` // 默认 target；自定义组名须合法
	Role  string            `json:"role,omitempty"`
	Vars  map[string]string `json:"vars,omitempty"`
}

var reGroup = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// NodeList 归一化节点 IP 列表（去重）。
func NodeList(nodes []Node, s agent.Slots) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(ip string) {
		ip = strings.TrimSpace(ip)
		if ip == "" || seen[ip] {
			return
		}
		seen[ip] = true
		out = append(out, ip)
	}
	for _, n := range nodes {
		add(n.IP)
	}
	for _, ip := range s.Nodes {
		add(ip)
	}
	add(s.Target)
	return out
}

// BuildInventory 依据工作区节点与本次 SSH 凭据合成多节点 inventory 与 host_vars。
// 明文口令绝不落盘：仅以 lookup('env','OPDEPLOY_SSH_PASSWORD') 引用进程环境变量。
func BuildInventory(nodes []Node, s agent.Slots, user string, port int, passwordEnv bool, privateKeyPath string) (string, map[string]string) {
	if user == "" {
		user = "root"
	}
	if port <= 0 {
		port = 22
	}
	ips := NodeList(nodes, s)
	if len(ips) == 0 {
		ips = []string{"127.0.0.1"}
	}
	nodeByIP := map[string]Node{}
	for _, n := range nodes {
		if ip := strings.TrimSpace(n.IP); ip != "" {
			nodeByIP[ip] = n
		}
	}
	groups := map[string][]string{}
	order := []string{}
	for _, ip := range ips {
		g := strings.TrimSpace(nodeByIP[ip].Group)
		if g == "" || !reGroup.MatchString(g) {
			g = "target"
		}
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], ip)
	}
	var inv strings.Builder
	for _, g := range order {
		inv.WriteString("[" + g + "]\n")
		for _, ip := range groups[g] {
			inv.WriteString(fmt.Sprintf("%s ansible_user=%s ansible_port=%d ansible_ssh_host_key_checking=False\n", ip, user, port))
		}
	}
	varsBlock := ""
	if passwordEnv {
		varsBlock += "ansible_password={{ lookup('env', 'OPDEPLOY_SSH_PASSWORD') }}\n"
	}
	if privateKeyPath != "" {
		varsBlock += fmt.Sprintf("ansible_ssh_private_key_file=%s\n", privateKeyPath)
	}
	if varsBlock != "" {
		// [all:vars] 对全部自定义分组生效
		inv.WriteString("[all:vars]\n" + varsBlock)
	}

	hostVars := map[string]string{}
	for idx, ip := range ips {
		n := nodeByIP[ip]
		role := strings.TrimSpace(n.Role)
		if role == "" {
			role = "node"
		}
		body := fmt.Sprintf("node_role: \"%s\"\nnode_index: %d\n", escapeYAML(role), idx+1)
		keys := []string{}
		for k := range s.Params {
			keys = append(keys, k)
		}
		for k := range n.Vars {
			keys = append(keys, k)
		}
		for _, k := range keys {
			if !reGroup.MatchString(k) {
				continue
			}
			v := n.Vars[k]
			if v == "" {
				v = s.Params[k]
			}
			if v == "" {
				continue
			}
			if strings.ContainsAny(v, "\n\r") {
				continue
			}
			body += fmt.Sprintf("%s: \"%s\"\n", k, escapeYAML(v))
		}
		hostVars["host_vars/"+ip+".yml"] = body
	}
	return inv.String(), hostVars
}

func escapeYAML(v string) string {
	v = strings.ReplaceAll(v, "\\", "\\\\")
	return strings.ReplaceAll(v, "\"", "\\\"")
}

// PackageName 规划中的 rpm 包名（仓库 catalog 命中时以真实路径为准）。
func PackageName(service, version, arch string) string {
	if arch == "" {
		arch = "x86_64"
	}
	return fmt.Sprintf("%s-%s.%s.rpm", service, version, arch)
}

// YumPackage 锁定版本的 yum 包名。
func YumPackage(service, version string) string {
	return service + "-" + version + "*"
}
