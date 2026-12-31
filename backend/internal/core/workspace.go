package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"opdeploy/internal/ai"
	"opdeploy/internal/compiler"
	"opdeploy/internal/model"
	"opdeploy/internal/probe"
	"opdeploy/internal/template"
)

type WorkspaceRequest struct {
	Name         string            `json:"name"`
	Service      string            `json:"service"`
	Architecture string            `json:"architecture"` // standalone | cluster | custom
	Description  string            `json:"description"`
	TemplateID   uint              `json:"template_id"`
	Nodes        []compiler.Node   `json:"nodes"`
	Params       map[string]string `json:"params"`
}

type WorkspaceView struct {
	model.Workspace
	Template   *template.View      `json:"template,omitempty"`
	Nodes      []compiler.Node     `json:"nodes"`
	Params     map[string]string   `json:"params"`
	Env        *probe.EnvSnapshot  `json:"env,omitempty"`
	Messages   []model.ChatMessage `json:"messages"`
	LatestPlan *PlanView           `json:"latest_plan,omitempty"`
	LastTask   *TaskView           `json:"last_task,omitempty"`
}

type ChatResult struct {
	Plan       *PlanView `json:"plan,omitempty"`
	Reply      string    `json:"reply"`
	LLMEnabled bool      `json:"llm_enabled"`
	Source     string    `json:"source"`
}

func (c *Core) ListWorkspaces() ([]model.Workspace, error) {
	var list []model.Workspace
	err := c.DB.Order("id asc").Find(&list).Error
	return list, err
}

// CreateWorkspace 不限制服务名称与架构，完全由用户自定义或 AI 推导。
func (c *Core) CreateWorkspace(req WorkspaceRequest, role string) (WorkspaceView, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 64 {
		return WorkspaceView{}, errors.New("工作区名称不能为空且不超过 64 字符")
	}
	service := strings.TrimSpace(req.Service)
	if service == "" {
		service = "custom"
	}
	arch := strings.TrimSpace(req.Architecture)
	if arch == "" {
		arch = "standalone"
	}
	var exists model.Workspace
	if err := c.DB.Where("name = ?", name).First(&exists).Error; err == nil {
		return WorkspaceView{}, errors.New("工作区名称已存在，请换一个名称")
	}
	if req.TemplateID > 0 {
		var t model.Template
		if err := c.DB.First(&t, req.TemplateID).Error; err != nil {
			return WorkspaceView{}, errors.New("绑定模板不存在")
		}
		if service == "custom" {
			service = t.Service
		}
	}
	w := model.Workspace{
		Name: name, Service: service, Architecture: arch,
		Description: strings.TrimSpace(req.Description), TemplateID: req.TemplateID,
		NodesJSON: marshal(req.Nodes), ParamsJSON: marshal(req.Params),
	}
	if err := c.DB.Create(&w).Error; err != nil {
		return WorkspaceView{}, err
	}
	c.Audit("workspace.create", name, role, "", "创建", fmt.Sprintf("%s / %s / template=%d", service, arch, req.TemplateID))
	return c.GetWorkspace(w.ID)
}

// UpdateWorkspace 调整工作区绑定模板、节点、参数与说明
func (c *Core) UpdateWorkspace(id uint, req WorkspaceRequest, role string) (WorkspaceView, error) {
	if role == model.RoleAuditor {
		return WorkspaceView{}, errors.New("权限拦截：审计只读角色不可修改工作区")
	}
	var w model.Workspace
	if err := c.DB.First(&w, id).Error; err != nil {
		return WorkspaceView{}, err
	}
	if req.Name != "" {
		w.Name = strings.TrimSpace(req.Name)
	}
	if req.Service != "" {
		w.Service = strings.TrimSpace(req.Service)
	}
	if req.Architecture != "" {
		w.Architecture = strings.TrimSpace(req.Architecture)
	}
	if req.Description != "" {
		w.Description = strings.TrimSpace(req.Description)
	}
	w.TemplateID = req.TemplateID
	if req.Nodes != nil {
		w.NodesJSON = marshal(req.Nodes)
	}
	if req.Params != nil {
		w.ParamsJSON = marshal(req.Params)
	}
	if err := c.DB.Save(&w).Error; err != nil {
		return WorkspaceView{}, err
	}
	c.Audit("workspace.update", w.Name, role, "", "已更新", fmt.Sprintf("template=%d", w.TemplateID))
	return c.GetWorkspace(id)
}

func (c *Core) GetWorkspace(id uint) (WorkspaceView, error) {
	var w model.Workspace
	if err := c.DB.First(&w, id).Error; err != nil {
		return WorkspaceView{}, err
	}
	var msgs []model.ChatMessage
	_ = c.DB.Where("workspace_id = ?", id).Order("id asc").Find(&msgs).Error
	nodes, _ := template.ParseNodes(w.NodesJSON)
	params := map[string]string{}
	_ = json.Unmarshal([]byte(w.ParamsJSON), &params)
	var env *probe.EnvSnapshot
	if w.EnvJSON != "" {
		var snap probe.EnvSnapshot
		if json.Unmarshal([]byte(w.EnvJSON), &snap) == nil {
			env = &snap
		}
	}
	view := WorkspaceView{Workspace: w, Nodes: nodes, Params: params, Env: env, Messages: msgs}
	if w.TemplateID > 0 {
		var t model.Template
		if err := c.DB.First(&t, w.TemplateID).Error; err == nil {
			if tv, err := template.ToView(t); err == nil {
				view.Template = &tv
			}
		}
	}
	if w.LatestPlanID > 0 {
		if p, err := c.getPlan(w.LatestPlanID); err == nil && p.WorkspaceID == id {
			pv := c.planView(p)
			view.LatestPlan = &pv
			if p.TaskID != "" {
				if t, err := c.TaskDetail(p.TaskID); err == nil {
					view.LastTask = &t
				}
			}
		}
	}
	return view, nil
}

func (c *Core) AddChatMessage(workspaceID uint, role, text string) error {
	var w model.Workspace
	if err := c.DB.First(&w, workspaceID).Error; err != nil {
		return err
	}
	if len(text) > 16000 {
		text = text[:16000]
	}
	return c.DB.Create(&model.ChatMessage{WorkspaceID: workspaceID, Role: role, Text: text}).Error
}

// Chat 在工作区内对话：AI/模板生成或调整产物并落为最新 Plan，所有修正只作用于本工作区。
func (c *Core) Chat(ctx context.Context, workspaceID uint, text, role, env string, allowCleanup bool) (ChatResult, error) {
	if _, err := c.GetWorkspace(workspaceID); err != nil {
		return ChatResult{}, err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ChatResult{}, errors.New("对话内容不能为空")
	}
	if strings.Contains(text, "工作区名称已存在") {
		return ChatResult{}, errors.New("消息内容不合法")
	}
	_ = c.AddChatMessage(workspaceID, "user", text)
	pv, err := c.CreatePlan(ctx, text, env, role, workspaceID, allowCleanup)
	if err != nil {
		reply := "生成失败：" + err.Error()
		if errors.Is(err, ai.ErrLLMNotConfigured) || strings.Contains(err.Error(), "大模型未配置") {
			reply = "大模型未配置，无法按自然语言自动生成/修正 playbook。\n" +
				"请在「平台设置 → 大模型配置」填写 Base URL（如 DeepSeek / Ollama）与模型名并保存，即可立即生效；" +
				"或在「自定义模板」新建模板并绑定到本工作区，也可继续手工编辑左侧产物。"
		}
		_ = c.AddChatMessage(workspaceID, "agent", reply)
		return ChatResult{Reply: reply, LLMEnabled: c.CurrentLLM().Enabled(), Source: "error"}, err
	}
	var sb strings.Builder
	if len(pv.Blocked) > 0 || len(pv.Questions) > 0 {
		sb.WriteString("需要补充信息后再生成产物：\n")
		for _, q := range append(pv.Blocked, pv.Questions...) {
			sb.WriteString("- " + q + "\n")
		}
	} else {
		label := map[string]string{"ai": "AI 大模型", "template": "自定义模板", "starter": "nginx 示例种子"}[pv.Source]
		if label == "" {
			label = pv.Source
		}
		sb.WriteString(fmt.Sprintf("已基于%s生成 %d 份产物，6 门禁结果：%v。\n", label, len(pv.Files), pv.Gate.PassAll))
		if !pv.Gate.PassAll {
			for _, ch := range pv.Gate.Checks {
				if !ch.Pass {
					sb.WriteString("- 门禁未过 " + ch.ID + " " + ch.Name + "：" + ch.Detail + "\n")
				}
			}
		}
		sb.WriteString("请在左侧核对参数与文件内容，确认无误后勾选核对并执行部署。")
	}
	_ = c.AddChatMessage(workspaceID, "agent", sb.String())
	return ChatResult{Plan: &pv, Reply: sb.String(), LLMEnabled: c.CurrentLLM().Enabled(), Source: pv.Source}, nil
}

// DeleteWorkspace 仅允许显式确认并填写原因后手动删除；保留 Plan/Task 历史供审计追溯。
func (c *Core) DeleteWorkspace(id uint, confirm bool, reason, role string) error {
	if !confirm {
		return errors.New("删除工作区须显式确认（confirm=true），系统不会自动清理工作区")
	}
	if strings.TrimSpace(reason) == "" {
		return errors.New("删除工作区须填写原因以便审计留痕")
	}
	var w model.Workspace
	if err := c.DB.First(&w, id).Error; err != nil {
		return err
	}
	if err := c.DB.Where("workspace_id = ?", id).Delete(&model.ChatMessage{}).Error; err != nil {
		return err
	}
	if err := c.DB.Delete(&w).Error; err != nil {
		return err
	}
	c.Audit("workspace.delete", w.Name, role, "", "已删除", strings.TrimSpace(reason))
	return nil
}

// WorkspaceFailedTask 返回该工作区最近一次失败任务。
func (c *Core) WorkspaceFailedTask(workspaceID uint) (*TaskView, error) {
	var planIDs []uint
	_ = c.DB.Model(&model.Plan{}).Where("workspace_id = ?", workspaceID).Pluck("id", &planIDs).Error
	if len(planIDs) == 0 {
		return nil, nil
	}
	var t model.Task
	if err := c.DB.Where("plan_id IN ? AND status = ?", planIDs, model.StageFailed).Order("id desc").First(&t).Error; err != nil {
		return nil, nil
	}
	view, err := c.TaskDetail(t.TaskID)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func (c *Core) workspaceErrorContext(workspaceID uint) (string, []string, map[string]string, string) {
	w, err := c.GetWorkspace(workspaceID)
	if err != nil {
		return "", nil, nil, ""
	}
	errText := ""
	logs := []string{}
	task, _ := c.WorkspaceFailedTask(workspaceID)
	if task != nil {
		errText, logs = task.ErrorText, task.Logs
	}
	files := map[string]string{}
	if w.LatestPlan != nil {
		files = w.LatestPlan.Files
		g := w.LatestPlan.Gate
		var failed []string
		for _, ch := range g.Checks {
			if !ch.Pass {
				failed = append(failed, ch.ID+" "+ch.Name+": "+ch.Detail)
			}
		}
		if errText == "" && len(failed) > 0 {
			errText = strings.Join(failed, "\n")
		}
	}
	return errText, logs, files, w.Service
}

// EnvSnapshot 返回工作区最近一次只读环境采集结果。
func (c *Core) EnvSnapshot(workspaceID uint) *probe.EnvSnapshot {
	var w model.Workspace
	if err := c.DB.First(&w, workspaceID).Error; err != nil || w.EnvJSON == "" {
		return nil
	}
	var snap probe.EnvSnapshot
	if json.Unmarshal([]byte(w.EnvJSON), &snap) != nil {
		return nil
	}
	return &snap
}

// EnvFacts 返回可直接注入 AI 提示词的环境事实文本。
func (c *Core) EnvFacts(workspaceID uint) string {
	return c.EnvSnapshot(workspaceID).PromptText()
}

// SaveProbeSnapshot 缓存环境采集结果并审计；凭据不落库。
func (c *Core) SaveProbeSnapshot(workspaceID uint, snap probe.EnvSnapshot, role string) error {
	var w model.Workspace
	if err := c.DB.First(&w, workspaceID).Error; err != nil {
		return err
	}
	ok := 0
	for _, h := range snap.Hosts {
		if h.Reachable {
			ok++
		}
	}
	if err := c.DB.Model(&model.Workspace{}).Where("id = ?", workspaceID).
		Update("env_json", marshal(snap)).Error; err != nil {
		return err
	}
	c.Audit("workspace.probe", w.Name, role, "", fmt.Sprintf("采集 %d/%d 台", ok, len(snap.Hosts)),
		fmt.Sprintf("OS/架构/包管理器/源/端口只读探测，可达=%d/%d", ok, len(snap.Hosts)))
	return nil
}
