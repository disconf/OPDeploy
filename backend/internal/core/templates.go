package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"opdeploy/internal/agent"
	"opdeploy/internal/compiler"
	"opdeploy/internal/model"
	"opdeploy/internal/template"
)

var regexpParamKey = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

type TemplateRequest struct {
	Name         string                `json:"name"`
	Service      string                `json:"service"`
	Architecture string                `json:"architecture"`
	Description  string                `json:"description"`
	Source       string                `json:"source"`
	Params       []template.ParamField `json:"params"`
	Nodes        []compiler.Node       `json:"nodes"`
	Files        map[string]string     `json:"files"`
}

func (c *Core) ListTemplates() ([]template.View, error) {
	var list []model.Template
	if err := c.DB.Order("id asc").Find(&list).Error; err != nil {
		return nil, err
	}
	out := make([]template.View, 0, len(list))
	for _, t := range list {
		v, err := template.ToView(t)
		if err == nil {
			out = append(out, v)
		}
	}
	return out, nil
}

func (c *Core) GetTemplate(id uint) (template.View, error) {
	var t model.Template
	if err := c.DB.First(&t, id).Error; err != nil {
		return template.View{}, err
	}
	return template.ToView(t)
}

func (c *Core) buildTemplateModel(req TemplateRequest) (model.Template, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 64 {
		return model.Template{}, errors.New("模板名称不能为空且不超过 64 字符")
	}
	if err := template.ValidateFiles(req.Files); err != nil {
		return model.Template{}, err
	}
	for _, p := range req.Params {
		if !regexpParamKey.MatchString(p.Key) {
			return model.Template{}, fmt.Errorf("非法参数键: %s", p.Key)
		}
	}
	arch := strings.TrimSpace(req.Architecture)
	if arch == "" {
		arch = "standalone"
	}
	src := strings.TrimSpace(req.Source)
	if src == "" {
		src = "manual"
	}
	return model.Template{
		Name: name, Service: strings.TrimSpace(req.Service), Architecture: arch,
		Description: strings.TrimSpace(req.Description), Source: src,
		ParamsJSON: marshal(req.Params), NodesJSON: marshal(req.Nodes), FilesJSON: marshal(req.Files),
	}, nil
}

func (c *Core) CreateTemplate(req TemplateRequest, role string) (template.View, error) {
	if role == model.RoleAuditor {
		return template.View{}, errors.New("权限拦截：审计只读角色不可创建模板")
	}
	t, err := c.buildTemplateModel(req)
	if err != nil {
		return template.View{}, err
	}
	var exists model.Template
	if err := c.DB.Where("name = ?", t.Name).First(&exists).Error; err == nil {
		return template.View{}, errors.New("模板名称已存在")
	}
	if err := c.DB.Create(&t).Error; err != nil {
		return template.View{}, err
	}
	c.Audit("template.create", t.Name, role, "", "创建", fmt.Sprintf("%s / %s", t.Service, t.Architecture))
	return template.ToView(t)
}

func (c *Core) UpdateTemplate(id uint, req TemplateRequest, role string) (template.View, error) {
	if role == model.RoleAuditor {
		return template.View{}, errors.New("权限拦截：审计只读角色不可修改模板")
	}
	var t model.Template
	if err := c.DB.First(&t, id).Error; err != nil {
		return template.View{}, err
	}
	nt, err := c.buildTemplateModel(req)
	if err != nil {
		return template.View{}, err
	}
	t.Name = nt.Name
	t.Service = nt.Service
	t.Architecture = nt.Architecture
	t.Description = nt.Description
	t.ParamsJSON = nt.ParamsJSON
	t.NodesJSON = nt.NodesJSON
	t.FilesJSON = nt.FilesJSON
	if err := c.DB.Save(&t).Error; err != nil {
		return template.View{}, err
	}
	c.Audit("template.update", t.Name, role, "", "已更新", fmt.Sprintf("%s / %s", t.Service, t.Architecture))
	return template.ToView(t)
}

func (c *Core) DeleteTemplate(id uint, confirm bool, role string) error {
	if role == model.RoleAuditor {
		return errors.New("权限拦截：审计只读角色不可删除模板")
	}
	if !confirm {
		return errors.New("删除自定义模板须显式确认（confirm=true）")
	}
	var t model.Template
	if err := c.DB.First(&t, id).Error; err != nil {
		return err
	}
	if err := c.DB.Delete(&t).Error; err != nil {
		return err
	}
	c.Audit("template.delete", t.Name, role, "", "已删除", "用户手动删除")
	return nil
}

// SaveWorkspaceAsTemplate 把当前工作区产物沉淀为可复用自定义模板（自动排除 inventory/host_vars）
func (c *Core) SaveWorkspaceAsTemplate(workspaceID uint, name, description, role string) (template.View, error) {
	w, err := c.GetWorkspace(workspaceID)
	if err != nil {
		return template.View{}, err
	}
	if w.LatestPlan == nil || len(w.LatestPlan.Files) == 0 {
		return template.View{}, errors.New("当前工作区尚无产物可沉淀为模板")
	}
	clean := map[string]string{}
	for k, v := range w.LatestPlan.Files {
		if k == "inventory" || strings.HasPrefix(k, "host_vars/") {
			continue
		}
		clean[k] = v
	}
	var params []template.ParamField
	var nodes []compiler.Node
	if w.Template != nil {
		params = w.Template.Params
		nodes = w.Template.Nodes
	}
	return c.CreateTemplate(TemplateRequest{
		Name: name, Service: w.Service, Architecture: w.Architecture,
		Description: description, Source: "ai",
		Params: params, Nodes: nodes, Files: clean,
	}, role)
}

// ImportStarterTemplate 导入一份已验证的 nginx 示例产物作为可自由编辑的自定义模板（非服务蓝图）
func (c *Core) ImportStarterTemplate(role string) (template.View, error) {
	if role == model.RoleAuditor {
		return template.View{}, errors.New("权限拦截：审计只读角色不可导入模板")
	}
	name := "nginx 示例模板（可编辑）"
	var exists model.Template
	if err := c.DB.Where("name = ?", name).First(&exists).Error; err == nil {
		return template.ToView(exists)
	}
	s := agent.Slots{
		Service: "nginx", Version: "1.27.2", Target: "127.0.0.1", Mode: "pkg",
		Arch: "x86_64", Workers: 2, Ports: []int{80}, Features: []string{"最小配置"},
	}
	decision := c.decideArtifact(s, c.Cfg.RepoBaseURL)
	files := compiler.CompileNginxWith(s, c.Cfg.RepoBaseURL, decision).Files
	for k, v := range files {
		v = strings.ReplaceAll(v, `nginx_version: "1.27.2"`, `nginx_version: "{{ tpl.version }}"`)
		v = strings.ReplaceAll(v, `nginx_http_port: "80"`, `nginx_http_port: "{{ tpl.http_port }}"`)
		v = strings.ReplaceAll(v, `nginx_ssl_port: "443"`, `nginx_ssl_port: "{{ tpl.ssl_port }}"`)
		v = strings.ReplaceAll(v, `nginx_worker_processes: 2`, `nginx_worker_processes: {{ tpl.workers }}`)
		v = strings.ReplaceAll(v, `nginx_worker_processes: "2"`, `nginx_worker_processes: "{{ tpl.workers }}"`)
		v = strings.ReplaceAll(v, `nginx_upstream: "127.0.0.1:8080"`, `nginx_upstream: "{{ tpl.upstream }}"`)
		files[k] = v
	}
	params := []template.ParamField{
		{Key: "version", Label: "Nginx 版本", Default: "1.27.2", Required: true},
		{Key: "http_port", Label: "HTTP 端口", Default: "80"},
		{Key: "ssl_port", Label: "SSL 端口", Default: "443"},
		{Key: "workers", Label: "worker 进程数", Default: "2"},
		{Key: "upstream", Label: "反向代理 upstream", Default: "127.0.0.1:8080"},
	}
	// JSON 序列化校验，确保模板文件集合法
	if _, err := json.Marshal(files); err != nil {
		return template.View{}, err
	}
	return c.CreateTemplate(TemplateRequest{
		Name: name, Service: "nginx", Architecture: "standalone",
		Description: "由平台已验证的 nginx 产物转成的自定义示例，可任意修改参数、文件与节点拓扑",
		Source: "starter", Params: params, Files: files,
	}, role)
}
