package core

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"opdeploy/internal/agent"
	"opdeploy/internal/compiler"
	"opdeploy/internal/gate"
	"opdeploy/internal/model"
	"opdeploy/internal/template"
)

// UpdatePlanRequest 人工核对阶段的手动参数/产物调整
type UpdatePlanRequest struct {
	Slots *agent.Slots      `json:"slots,omitempty"`
	Files map[string]string `json:"files,omitempty"`
}

var reYAMLVal = regexp.MustCompile(`(?m)^\s*([a-z0-9_]+)\s*:\s*"?([^"\n#]+)"?\s*$`)

// decideArtifact 制品来源决策：软件仓库 catalog 精确匹配 → 公网官方源 rpm → 系统 yum。
// 三者最终均由 yum/dnf/apt 包管理器安装，自动解析依赖。
func (c *Core) decideArtifact(s agent.Slots, repoBase string) compiler.ArtifactDecision {
	arch := s.Arch
	if arch == "" {
		arch = "x86_64"
	}
	pref := s.ArtifactSource
	if pref == "" {
		pref = "auto"
	}
	var a model.Artifact
	err := c.DB.Where("name = ? AND version = ? AND arch = ? AND kind = ? AND (format = ? OR format = '')",
		s.Service, s.Version, arch, "pkg", "rpm").First(&a).Error
	if err == nil && len(a.SHA256) == 64 {
		if pref == "local_repo" || pref == "auto" {
			return compiler.ArtifactDecision{
				Source:   "local_repo",
				Reason:   "软件仓库 catalog 命中匹配 rpm，sha256 已校验",
				Package:  filepath.Base(a.Path),
				SHA256:   strings.ToLower(a.SHA256),
				RepoBase: repoBase,
			}
		}
	}
	pkg := compiler.PackageName(s.Service, s.Version, arch)
	switch pref {
	case "local_repo":
		return compiler.ArtifactDecision{
			Source:   "local_repo",
			Reason:   "软件仓库无精确匹配 rpm，执行时按产物定义回退公网源与系统 yum；建议先回灌制品",
			Package:  pkg,
			RepoBase: repoBase,
		}
	case "yum":
		return compiler.ArtifactDecision{
			Source: "yum",
			Reason: "按人工选择走系统 yum/dnf 安装锁定版本（自动解决依赖）",
		}
	default:
		return compiler.ArtifactDecision{
			Source: "public_rpm",
			Reason: fmt.Sprintf("软件仓库无匹配 rpm，改用 %s 官方/系统源安装锁定版本（自动解决依赖）", s.Service),
		}
	}
}

// UpdatePlan 人工修改参数或产物后重跑 6 门禁，重置核对状态。
// 若工作区绑定了自定义模板，参数变更会触发模板重新渲染；否则将参数同步到 defaults/group_vars。
func (c *Core) UpdatePlan(id uint, req UpdatePlanRequest, role string) (PlanView, error) {
	p, err := c.getPlan(id)
	if err != nil {
		return PlanView{}, err
	}
	if role == model.RoleAuditor {
		return c.planView(p), errors.New("权限拦截：审计只读角色不可修改产物")
	}
	s := c.planSlots(p)
	files := c.planFiles(p)
	if req.Slots != nil {
		ns := *req.Slots
		if ns.Service != "" {
			s.Service = strings.ToLower(ns.Service)
		}
		if ns.Version != "" {
			if strings.EqualFold(ns.Version, "latest") {
				return c.planView(p), errors.New("禁止使用 latest 浮动版本")
			}
			s.Version = ns.Version
		}
		if ns.Target != "" {
			if strings.ContainsAny(ns.Target, " \t\r\n") {
				return c.planView(p), errors.New("目标服务器地址不合法")
			}
			s.Target = ns.Target
		}
		s.Arch = ns.Arch
		s.OS = ns.OS
		s.Workers = ns.Workers
		s.Ports = ns.Ports
		s.Upstream = ns.Upstream
		s.ArtifactSource = ns.ArtifactSource
		s.SSHUser = ns.SSHUser
		s.SSHPort = ns.SSHPort
		s.ClusterMode = ns.ClusterMode
		s.Nodes = ns.Nodes
		s.Roles = ns.Roles
		if ns.Params != nil {
			s.Params = ns.Params
		}
		if ns.Features != nil {
			s.Features = ns.Features
		}
		// 模板驱动：按新参数重新渲染模板
		if p.WorkspaceID > 0 {
			var w model.Workspace
			if err := c.DB.First(&w, p.WorkspaceID).Error; err == nil && w.TemplateID > 0 {
				var t model.Template
				if err := c.DB.First(&t, w.TemplateID).Error; err == nil {
					rendered, err := template.Render(t, s.Params, c.planNodes(p.WorkspaceID, s))
					if err != nil {
						return c.planView(p), err
					}
					files = rendered
				}
			}
		}
		applySlotsToFiles(files, s)
		if len(s.Params) > 0 {
			applyParamsToFiles(files, s.Params)
		}
		if d := c.decideArtifact(s, c.Cfg.RepoBaseURL); d.Source == "local_repo" && d.SHA256 != "" {
			applyArtifactSHA(files, d.SHA256)
		}
	}
	if len(req.Files) > 0 {
		for k, v := range req.Files {
			if strings.Contains(k, "..") || strings.HasPrefix(k, "inventory") || strings.HasPrefix(k, "host_vars/") || strings.HasSuffix(k, ".key") {
				return c.planView(p), fmt.Errorf("禁止修改系统托管文件 %s", k)
			}
			if _, exists := files[k]; !exists {
				return c.planView(p), fmt.Errorf("不允许新增产物文件 %s：请先让 AI 生成或在模板中定义", k)
			}
			if template.HasSecret(v) {
				return c.planView(p), fmt.Errorf("产物 %s 含疑似明文凭据", k)
			}
			files[k] = v
		}
		if err := template.ValidateFiles(files); err != nil {
			return c.planView(p), err
		}
		syncSlotsFromDefaults(&s, files)
	}
	g := gate.Run(files, true, gate.Options{AllowCleanup: p.AllowCleanup})
	stage := model.StageGenerated
	if g.PassAll {
		stage = model.StageGatePassed
	}
	p.SlotsJSON = s.JSON()
	p.FilesJSON = marshal(files)
	p.GateJSON = marshal(g)
	p.Stage = stage
	p.Reviewed = false
	p.DryRun = false
	if err := c.DB.Save(p).Error; err != nil {
		return PlanView{}, err
	}
	c.Audit("plan.update", s.Target, role, p.Env, stage, fmt.Sprintf("人工修改参数/产物，门禁=%v", g.PassAll))
	return c.planView(p), nil
}

// applySlotsToFiles 将核心槽位同步到任意产物变量文件中的同名/同后缀变量，
// 让自定义 playbook 在人工改参数后无需重新编译即可生效。
func applySlotsToFiles(files map[string]string, s agent.Slots) {
	mapping := map[string]string{}
	if s.Version != "" {
		mapping["version"] = s.Version
	}
	if s.Arch != "" {
		mapping["arch"] = s.Arch
	}
	if s.ArtifactSource != "" {
		mapping["artifact_source"] = s.ArtifactSource
	}
	if s.Upstream != "" {
		mapping["upstream"] = s.Upstream
	}
	if len(s.Ports) > 0 {
		mapping["http_port"] = strconv.Itoa(s.Ports[0])
	}
	if s.Workers > 0 {
		mapping["worker_processes"] = strconv.Itoa(s.Workers)
	}
	names := []string{"group_vars/all.yml"}
	for k := range files {
		if strings.HasSuffix(k, "/defaults/main.yml") {
			names = append(names, k)
		}
	}
	for _, name := range names {
		lines := strings.Split(files[name], "\n")
		for i, line := range lines {
			m := reYAMLVal.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			key, val := m[1], m[2]
			for suffix, nv := range mapping {
				if strings.HasSuffix(key, suffix) {
					if strings.HasPrefix(val, "true") || strings.HasPrefix(val, "false") {
						continue
					}
					prefix := strings.TrimSpace(strings.SplitN(line, ":", 2)[0])
					if suffix == "http_port" || suffix == "worker_processes" {
						lines[i] = fmt.Sprintf("%s: %s", prefix, nv)
					} else {
						lines[i] = fmt.Sprintf("%s: \"%s\"", prefix, nv)
					}
					break
				}
			}
		}
		files[name] = strings.Join(lines, "\n")
	}
}

func applyArtifactSHA(files map[string]string, sha string) {
	for name, text := range files {
		if !strings.HasSuffix(name, "/defaults/main.yml") {
			continue
		}
		re := regexp.MustCompile(`(?m)^(\s*[a-z0-9_]*sha256\s*:\s*).*$`)
		if re.MatchString(text) {
			files[name] = re.ReplaceAllString(text, fmt.Sprintf(`${1}"%s"`, sha))
			return
		}
	}
	files["group_vars/all.yml"] += fmt.Sprintf("artifact_sha256: \"%s\"\n", sha)
}

// applyParamsToFiles 将用户参数同步到 defaults/main.yml 与 group_vars/all.yml，
// 让任意自定义 playbook 的变量无需重新编译即可生效。
func applyParamsToFiles(files map[string]string, params map[string]string) {
	targets := []string{"group_vars/all.yml"}
	for k := range files {
		if strings.HasSuffix(k, "/defaults/main.yml") {
			targets = append(targets, k)
		}
	}
	for _, name := range targets {
		text := files[name]
		for key, val := range params {
			re := regexp.MustCompile(`(?m)^(\s*` + regexp.QuoteMeta(key) + `\s*:\s*).*$`)
			line := fmt.Sprintf(`${1}"%s"`, strings.ReplaceAll(val, "\"", "\\\""))
			if re.MatchString(text) {
				text = re.ReplaceAllString(text, line)
			}
		}
		files[name] = text
	}
	// 未在 defaults/group_vars 中声明的参数，追加到 group_vars/all.yml，保证 Ansible 可引用
	all := files["group_vars/all.yml"]
	var extra []string
	for key, val := range params {
		re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `\s*:`)
		found := re.MatchString(all)
		if !found {
			for _, name := range targets {
				if re.MatchString(files[name]) {
					found = true
					break
				}
			}
		}
		if !found {
			extra = append(extra, fmt.Sprintf("%s: \"%s\"", key, strings.ReplaceAll(val, "\"", "\\\"")))
		}
	}
	if len(extra) > 0 {
		if all != "" && !strings.HasSuffix(all, "\n") {
			all += "\n"
		}
		files["group_vars/all.yml"] = all + strings.Join(extra, "\n") + "\n"
	}
}

// syncSlotsFromDefaults 从任意产物变量文件同步通用槽位
func syncSlotsFromDefaults(s *agent.Slots, files map[string]string) {
	vals := map[string]string{}
	for k, text := range files {
		if !strings.HasSuffix(k, "/defaults/main.yml") && !strings.HasPrefix(k, "group_vars/") {
			continue
		}
		for _, m := range reYAMLVal.FindAllStringSubmatch(text, -1) {
			vals[m[1]] = strings.TrimSpace(m[2])
		}
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v := vals[k]; v != "" {
				return v
			}
		}
		return ""
	}
	if v := pick("version", "service_version", "app_version", "nginx_version", "kafka_version", "keepalived_version", "hadoop_version"); v != "" && !strings.EqualFold(v, "latest") {
		s.Version = v
	}
	if v := pick("arch", "target_arch", "nginx_arch"); v != "" {
		s.Arch = v
	}
	if v := pick("artifact_source", "nginx_artifact_source"); v != "" {
		s.ArtifactSource = v
	}
	if v := pick("upstream", "nginx_upstream"); v != "" {
		s.Upstream = v
	}
	if v := pick("worker_processes", "nginx_worker_processes"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			s.Workers = n
		}
	}
	var ports []int
	for _, key := range []string{"http_port", "nginx_http_port", "broker_port", "kafka_broker_port", "namenode_port", "hadoop_namenode_port", "listen_port"} {
		if v := vals[key]; v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				ports = append(ports, n)
			}
		}
	}
	if len(ports) > 0 {
		s.Ports = ports
	}
}
