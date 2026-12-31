package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"opdeploy/internal/llm"
)

// Slots 需求槽位（FR-01）。缺失即追问，禁止猜测。
type Slots struct {
	Service  string   `json:"service"`
	Version  string   `json:"version"`
	Target   string   `json:"target"`
	Mode     string   `json:"mode"`
	Features []string `json:"features"`
	Ports    []int    `json:"ports"`
	Arch     string   `json:"arch"`
	OS       string   `json:"os"`
	Workers  int      `json:"workers"`
	Upstream       string   `json:"upstream"`
	CredRef        string   `json:"cred_ref"`
	ArtifactSource string   `json:"artifact_source,omitempty"` // auto | local_repo | public_rpm | yum
	SSHUser        string   `json:"ssh_user,omitempty"`
	SSHPort        int      `json:"ssh_port,omitempty"`
	ClusterMode    string            `json:"cluster_mode,omitempty"` // standalone | cluster
	Nodes          []string          `json:"nodes,omitempty"`        // 多节点 IP（集群）
	Roles          map[string]string `json:"roles,omitempty"`        // IP -> 角色，如 master/backup、controller/broker、namenode/datanode
	Params         map[string]string `json:"params,omitempty"`       // 服务差异化参数（如 vip、interface、vrid、broker_port、replication_factor）
	Derived        []string `json:"derived"`
}

// ParseResult 解析结果，Questions 非空时阻断生成并追问。
type ParseResult struct {
	Slots     Slots    `json:"slots"`
	Questions []string `json:"questions"`
	Blocked   []string `json:"blocked"`
	Source    string   `json:"source"` // llm | rule | hybrid
}

var (
	reIP    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reVer   = regexp.MustCompile(`\b(\d+\.\d+(?:\.\d+)?)\b`)
	reSvc   = regexp.MustCompile(`(?i)\b(nginx|kafka|keepalived|hadoop|mysql|redis|mongodb|tomcat|httpd|etcd|zookeeper|prometheus|minio)\b`)
	reCred  = regexp.MustCompile(`(?i)(password\s*[:=]|passwd\s*[:=]|密码\s*[:=是]|口令\s*[:=是])`)
	reWk    = regexp.MustCompile(`worker_processes\s*(?:改为|设为|=|:)?\s*(\d+)`)
	reVIP   = regexp.MustCompile(`(?i)(?:vip|虚拟\s*ip|漂移\s*ip)\s*[:=为]?\s*(\d{1,3}(?:\.\d{1,3}){3})`)
	reIface = regexp.MustCompile(`(?i)(?:网卡|interface)\s*[:=为]?\s*([a-z0-9_-]{2,16})`)
)

// ParseSlots 规则解析保证确定性；LLM 可用时做二次补充抽取并做白名单校验。
func ParseSlots(ctx context.Context, prompt string, client *llm.Client) ParseResult {
	res := ParseResult{Slots: Slots{Workers: 2}, Source: "rule"}
	p := strings.TrimSpace(prompt)

	if reCred.MatchString(p) {
		res.Blocked = append(res.Blocked, "严禁在对话中输入明文口令或密码；请在资源池配置 Vault 引用名 / SSH 密钥")
	}
	if m := reSvc.FindStringSubmatch(p); len(m) > 1 {
		res.Slots.Service = strings.ToLower(m[1])
	}
	if m := reVer.FindStringSubmatch(p); len(m) > 1 {
		res.Slots.Version = m[1]
	}
	ips := []string{}
	for _, ip := range reIP.FindAllString(p, -1) {
		dup := false
		for _, x := range ips {
			if x == ip {
				dup = true
				break
			}
		}
		if !dup {
			ips = append(ips, ip)
		}
	}
	vip := ""
	if m := reVIP.FindStringSubmatch(p); len(m) > 1 {
		vip = m[1]
		res.Slots.Params = map[string]string{"vip": vip}
	}
	if m := reIface.FindStringSubmatch(p); len(m) > 1 {
		if res.Slots.Params == nil {
			res.Slots.Params = map[string]string{}
		}
		res.Slots.Params["interface"] = m[1]
	}
	nodeIPs := []string{}
	for _, ip := range ips {
		if ip != vip {
			nodeIPs = append(nodeIPs, ip)
		}
	}
	if len(nodeIPs) > 0 {
		res.Slots.Target = nodeIPs[0]
	}
	if len(nodeIPs) > 1 {
		res.Slots.Nodes = nodeIPs
		res.Slots.ClusterMode = "cluster"
	}
	if strings.Contains(p, "集群") || strings.Contains(p, "高可用") || strings.Contains(p, "HA") {
		res.Slots.ClusterMode = "cluster"
	}
	if m := reWk.FindStringSubmatch(p); len(m) > 1 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 128 {
			res.Slots.Workers = n
		}
	}

	switch {
	case strings.Contains(p, "docker") || strings.Contains(p, "容器"):
		res.Slots.Mode = "docker"
	case strings.Contains(p, "k8s") || strings.Contains(p, "kubernetes"):
		res.Slots.Mode = "k8s"
	case strings.Contains(p, "云服务器") || strings.Contains(p, "云主机"):
		res.Slots.Mode = "cloud"
	case strings.Contains(p, "直接部署到服务器") || strings.Contains(p, "系统包") || strings.Contains(p, "服务器部署"):
		res.Slots.Mode = "pkg"
	default:
		res.Slots.Mode = "pkg"
		res.Slots.Derived = append(res.Slots.Derived, "未显式指定部署方式，按「直接部署到服务器(pkg)」推导，请人工确认")
	}

	if res.Slots.Service == "" || res.Slots.Service == "nginx" {
		if strings.Contains(p, "反向代理") {
			res.Slots.Features = append(res.Slots.Features, "反向代理")
		}
		if strings.Contains(p, "静态页面") || strings.Contains(p, "静态") {
			res.Slots.Features = append(res.Slots.Features, "静态页面")
		}
		if strings.Contains(p, "SSL") || strings.Contains(p, "ssl") || strings.Contains(p, "https") {
			res.Slots.Features = append(res.Slots.Features, "SSL")
		}
		if len(res.Slots.Features) == 0 {
			res.Slots.Features = []string{"最小配置"}
			res.Slots.Derived = append(res.Slots.Derived, "未指定功能特性，按最小配置生成")
		}
		if has(res.Slots.Features, "SSL") {
			res.Slots.Ports = []int{80, 443}
		} else {
			res.Slots.Ports = []int{80}
		}
	} else {
		if res.Slots.ClusterMode == "cluster" {
			res.Slots.Features = append(res.Slots.Features, "集群")
		}
		if len(res.Slots.Features) == 0 {
			res.Slots.Features = []string{"最小配置"}
		}
		switch res.Slots.Service {
		case "kafka":
			res.Slots.Ports = []int{9092}
		case "hadoop":
			res.Slots.Ports = []int{9870, 8088}
		case "keepalived":
			res.Slots.Ports = []int{}
		default:
			res.Slots.Ports = []int{80}
		}
	}

	// LLM 二次抽取：只补充规则未命中的字段，拒不采信未经批准的字段。
	if client != nil && client.Enabled() && len(res.Blocked) == 0 {
		sys := "你是运维部署需求槽位抽取器。只输出JSON，不要解释。字段仅限 service,version,target,mode,features,ports,arch,os,workers,upstream,cred_ref。禁止输出任何密码或密钥。无法确定的字段留空。"
		if txt, err := client.Complete(ctx, "plan", sys, prompt); err == nil {
			if m, err := llm.ExtractJSON(txt); err == nil {
				fillFromLLM(&res.Slots, m)
				res.Source = "hybrid"
			}
		}
	}

	if res.Slots.Service == "" {
		res.Questions = append(res.Questions, "请说明要部署的服务名（如 nginx / kafka / mysql）")
	}
	if res.Slots.Version == "" {
		res.Questions = append(res.Questions, "请指定服务版本（如 1.27.2），禁止使用 latest")
	}
	if res.Slots.Target == "" {
		res.Questions = append(res.Questions, "请填写目标服务器 IP，或从资源池勾选")
	}
	return res
}

func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func fillFromLLM(s *Slots, m map[string]any) {
	get := func(k string) string {
		if v, ok := m[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	if s.Service == "" {
		v := strings.ToLower(get("service"))
		if reSvc.MatchString(v) {
			s.Service = v
		}
	}
	if s.Version == "" {
		v := get("version")
		if reVer.MatchString(v) && v != "latest" {
			s.Version = v
		}
	}
	if s.Target == "" {
		v := get("target")
		if reIP.MatchString(v) {
			s.Target = v
		}
	}
	if v := get("arch"); v != "" && len(v) <= 24 {
		s.Arch = v
	}
	if v := get("os"); v != "" && len(v) <= 48 {
		s.OS = v
	}
	if v := get("upstream"); v != "" && len(v) <= 128 && !strings.Contains(v, "\n") {
		s.Upstream = v
	}
	if v := get("cred_ref"); v != "" && strings.HasPrefix(v, "vault:") {
		s.CredRef = v
	}
}

func (s Slots) JSON() string {
	b, _ := json.Marshal(s)
	return string(b)
}
