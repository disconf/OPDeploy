package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"opdeploy/internal/agent"
	"opdeploy/internal/ai"
	"opdeploy/internal/compiler"
	"opdeploy/internal/gate"
	"opdeploy/internal/model"
	"opdeploy/internal/probe"
	"opdeploy/internal/template"
)

type generated struct {
	Slots     agent.Slots
	Files     map[string]string
	Source    string
	Questions []string
	Blocked   []string
	Decision  compiler.ArtifactDecision
}

// generateForPlan 生成产物三条路径：自定义模板渲染 → AI 大模型生成 → 已验证 nginx 示例种子（仅未配 LLM 时兜底）。
// 平台不预置任何服务蓝图，任意服务/集群由自定义模板或 AI 生成。
func (c *Core) generateForPlan(ctx context.Context, prompt, env, role string, workspaceID uint, allowCleanup bool) (generated, error) {
	var w *model.Workspace
	if workspaceID > 0 {
		var row model.Workspace
		if err := c.DB.First(&row, workspaceID).Error; err != nil {
			return generated{}, err
		}
		w = &row
	}
	nodes, _ := template.ParseNodes(func() string {
		if w != nil {
			return w.NodesJSON
		}
		return ""
	}())
	params := map[string]string{}
	if w != nil {
		_ = json.Unmarshal([]byte(w.ParamsJSON), &params)
	}

	// 路径 1：工作区绑定了用户自定义模板 → 按参数渲染，不依赖 LLM
	if w != nil && w.TemplateID > 0 {
		var t model.Template
		if err := c.DB.First(&t, w.TemplateID).Error; err != nil {
			return generated{}, fmt.Errorf("工作区绑定模板不存在: %w", err)
		}
		files, err := template.Render(t, params, nodes)
		if err != nil {
			return generated{}, err
		}
		s := c.slotsFromWorkspace(w, params, files)
		d := c.decideArtifact(s, c.Cfg.RepoBaseURL)
		return generated{Slots: s, Files: files, Source: "template", Decision: d}, nil
	}

	// 路径 2：已配置大模型 → AI 按自然语言生成/修改完整产物（支持任意服务与集群拓扑）
	client := c.CurrentLLM()
	if client != nil && client.Enabled() {
		history := []string{}
		if w != nil {
			var msgs []model.ChatMessage
			_ = c.DB.Where("workspace_id = ?", w.ID).Order("id desc").Limit(6).Find(&msgs).Error
			for i := len(msgs) - 1; i >= 0; i-- {
				history = append(history, msgs[i].Role+": "+msgs[i].Text)
			}
		}
		svcName := ""
		arch := ""
		desc := ""
		wsName := ""
		var envSnap *probe.EnvSnapshot
		if w != nil {
			svcName, arch, desc, wsName = w.Service, w.Architecture, w.Description, w.Name
			envSnap = c.EnvSnapshot(w.ID)
		}
		envFacts := envSnap.PromptText()
		baseHistory := append([]string{}, history...)
		req := ai.GenerateRequest{
			WorkspaceName: wsName,
			Service:       svcName,
			Architecture:  arch,
			Description:   desc,
			Prompt:        prompt,
			Params:        params,
			Nodes:         nodes,
			EnvFacts:      envFacts,
			RepoFacts:     c.RepoFactsText(),
			AllowCleanup:  allowCleanup,
			History:       history,
		}
		// 生成 → 静态预检/门禁 → 失败则把具体错误回灌 AI 自愈（最多 2 轮）
		var res ai.GenerateResult
		var genErr error
		for attempt := 0; attempt < 3; attempt++ {
			res, genErr = ai.Generate(ctx, client, req)
			if genErr != nil {
				return generated{}, genErr
			}
			if len(res.Questions) > 0 {
				return generated{Source: "ai", Questions: res.Questions}, nil
			}
			g := gate.Run(res.Files, true, gate.Options{AllowCleanup: allowCleanup})
			if g.PassAll {
				break
			}
			if attempt == 2 {
				// 三轮仍未通过：保留产物并如实把门禁结果交给用户核对，绝不伪装修好
				break
			}
			var failed []string
			for _, ch := range g.Checks {
				if !ch.Pass {
					failed = append(failed, ch.ID+" "+ch.Name+": "+ch.Detail)
				}
			}
			for _, warn := range g.Warnings {
				failed = append(failed, warn)
			}
			req.FixHint = strings.Join(failed, "\n")
			req.History = append(append([]string{}, baseHistory...),
				"system: 上一版产物门禁未通过，请仅修复以下问题并输出完整 files：\n"+req.FixHint)
		}
		s := c.slotsFromAI(res, w)
		// 用真实采集事实覆盖 AI 猜测的架构与 OS，避免后续制品决策走错架构
		if primary := primaryHost(envSnap); primary != nil {
			if primary.Arch != "" && primary.Arch != "unknown" {
				s.Arch = primary.Arch
			}
			if primary.OS != "" {
				s.OS = strings.TrimSpace(primary.OS + " " + primary.OSVersion)
			}
		}
		if len(res.Nodes) > 0 {
			nodes = res.Nodes
		}
		if len(res.Params) > 0 {
			for k, v := range res.Params {
				s.Params[k] = v
			}
		}
		if len(nodes) > 0 {
			var ips []string
			for _, n := range nodes {
				if n.IP != "" {
					ips = append(ips, n.IP)
				}
			}
			s.Nodes = ips
			if s.Target == "" && len(ips) > 0 {
				s.Target = ips[0]
			}
		}
		d := c.decideArtifact(s, c.Cfg.RepoBaseURL)
		return generated{Slots: s, Files: res.Files, Source: "ai", Decision: d}, nil
	}

	// 路径 3：未配置 LLM 时，仅已验证的 nginx 示例种子可用；其他服务明确要求配置大模型或自定义模板
	if w != nil && w.Service != "" && !strings.EqualFold(w.Service, "nginx") {
		return generated{}, errors.New(ai.ErrLLMNotConfigured.Error() + "\n也可在「自定义模板」中新建模板并绑定到本工作区，无需大模型即可按参数渲染部署")
	}
	parsed := agent.ParseSlots(ctx, prompt, nil)
	if len(parsed.Blocked) > 0 || len(parsed.Questions) > 0 {
		return generated{Slots: parsed.Slots, Source: "starter", Questions: parsed.Questions, Blocked: parsed.Blocked}, nil
	}
	if parsed.Slots.Service != "" && !strings.EqualFold(parsed.Slots.Service, "nginx") {
		return generated{}, errors.New(ai.ErrLLMNotConfigured.Error() + "\n也可在「自定义模板」中新建模板后绑定到工作区，无需大模型即可按参数渲染部署")
	}
	s := parsed.Slots
	if w != nil {
		if w.Service != "" {
			s.Service = w.Service
		}
		if len(nodes) > 0 {
			s.Nodes = nil
			for _, n := range nodes {
				if n.IP != "" {
					s.Nodes = append(s.Nodes, n.IP)
				}
			}
			s.Target = s.Nodes[0]
		}
		for k, v := range params {
			if s.Params == nil {
				s.Params = map[string]string{}
			}
			s.Params[k] = v
		}
	}
	d := c.decideArtifact(s, c.Cfg.RepoBaseURL)
	files := compiler.CompileNginxWith(s, c.Cfg.RepoBaseURL, d).Files
	return generated{Slots: s, Files: files, Source: "starter", Decision: d}, nil
}

func primaryHost(s *probe.EnvSnapshot) *probe.HostEnv {
	if s == nil {
		return nil
	}
	for i := range s.Hosts {
		if s.Hosts[i].Reachable {
			return &s.Hosts[i]
		}
	}
	return nil
}

func (c *Core) slotsFromWorkspace(w *model.Workspace, params map[string]string, files map[string]string) agent.Slots {
	s := agent.Slots{
		Service: w.Service, Version: params["version"], Arch: params["arch"], OS: params["os"],
		ClusterMode: w.Architecture, Params: params, Features: []string{},
	}
	if s.Params == nil {
		s.Params = map[string]string{}
	}
	if nodes, _ := template.ParseNodes(w.NodesJSON); len(nodes) > 0 {
		for _, n := range nodes {
			if n.IP != "" {
				s.Nodes = append(s.Nodes, n.IP)
			}
		}
		s.Target = s.Nodes[0]
	}
	if s.Version == "" {
		s.Version = pickDefault(files, "version", "nginx_version", "service_version")
	}
	if s.Arch == "" {
		s.Arch = "x86_64"
	}
	if s.Mode == "" {
		s.Mode = "pkg"
	}
	return s
}

func (c *Core) slotsFromAI(res ai.GenerateResult, w *model.Workspace) agent.Slots {
	m := res.Slots
	get := func(k string) string {
		if v, ok := m[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	s := agent.Slots{
		Service: strings.ToLower(get("service")),
		Version: get("version"),
		Target:  get("target"),
		Mode:    get("mode"),
		Arch:    get("arch"),
		OS:      get("os"),
		Params:  map[string]string{},
	}
	if s.Service == "" && w != nil {
		s.Service = w.Service
	}
	if s.Mode == "" {
		s.Mode = "pkg"
	}
	for k, v := range res.Params {
		s.Params[k] = v
	}
	for _, key := range []string{"features", "ports"} {
		if raw, ok := m[key]; ok {
			b, _ := json.Marshal(raw)
			if key == "features" {
				_ = json.Unmarshal(b, &s.Features)
			} else {
				_ = json.Unmarshal(b, &s.Ports)
			}
		}
	}
	return s
}

// pickDefault 从产物 defaults/main.yml 中提取变量默认值
func pickDefault(files map[string]string, keys ...string) string {
	vals := map[string]string{}
	for k, text := range files {
		if !strings.HasSuffix(k, "/defaults/main.yml") && !strings.HasPrefix(k, "group_vars/") {
			continue
		}
		for _, m := range reYAMLVal.FindAllStringSubmatch(text, -1) {
			vals[m[1]] = strings.TrimSpace(m[2])
		}
	}
	for _, k := range keys {
		if v := vals[k]; v != "" && !strings.EqualFold(v, "latest") {
			return v
		}
	}
	return ""
}

// planNodes 从工作区节点定义还原节点清单；未显式定义时按 slots 补全。
func (c *Core) planNodes(workspaceID uint, s agent.Slots) []compiler.Node {
	if workspaceID > 0 {
		var w model.Workspace
		if err := c.DB.First(&w, workspaceID).Error; err == nil {
			if nodes, err := template.ParseNodes(w.NodesJSON); err == nil && len(nodes) > 0 {
				return nodes
			}
		}
	}
	ips := append([]string{}, s.Nodes...)
	if !contains(ips, s.Target) && s.Target != "" {
		ips = append(ips, s.Target)
	}
	out := make([]compiler.Node, 0, len(ips))
	for _, ip := range ips {
		out = append(out, compiler.Node{IP: ip, Group: "target", Role: s.Roles[ip]})
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

type inferredPaths struct {
	Install     string
	Config      string
	Log         string
	MainConfig  string
}

// inferPaths 从任意自定义产物中推断安装/配置/日志路径，不依赖内置服务蓝图。
func inferPaths(files map[string]string) inferredPaths {
	p := inferredPaths{Install: "/opt", Config: "", Log: "/var/log"}
	for name, content := range files {
		if strings.HasSuffix(name, ".j2") || strings.HasSuffix(name, ".properties") || strings.HasSuffix(name, ".xml") || strings.HasSuffix(name, ".conf") {
			if p.MainConfig == "" {
				p.MainConfig = content
			}
		}
		for _, line := range strings.Split(content, "\n") {
			line = strings.TrimSpace(line)
			for _, pair := range [][2]string{
				{"install_dir:", "install"}, {"config_path:", "config"}, {"log_dir:", "log"},
				{"conf_path:", "config"}, {"data_dir:", "install"},
			} {
				if strings.HasPrefix(line, pair[0]) {
					v := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, pair[0])), `"'`)
					if v == "" || strings.Contains(v, "{{") {
						continue
					}
					switch pair[1] {
					case "install":
						p.Install = v
					case "config":
						p.Config = v
					case "log":
						p.Log = v
					}
				}
			}
		}
	}
	if p.Config == "" {
		p.Config = p.Install + "/conf"
	}
	return p
}
