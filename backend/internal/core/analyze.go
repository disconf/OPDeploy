package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"opdeploy/internal/ai"
	"opdeploy/internal/ansible"
	"opdeploy/internal/model"
	"opdeploy/internal/template"
)

type WorkspaceAnalysis struct {
	WorkspaceID   uint              `json:"workspace_id"`
	LLMEnabled    bool              `json:"llm_enabled"`
	Source        string            `json:"source"` // ai | rule
	Summary       string            `json:"summary"`
	Cause         string            `json:"cause"`
	Suggestions   []string          `json:"suggestions"`
	Patches       map[string]string `json:"patches,omitempty"`
	Params        map[string]string `json:"params,omitempty"`
	RuleDiagnosis string            `json:"rule_diagnosis"`
	Notice        string            `json:"notice,omitempty"`
	TaskID        string            `json:"task_id,omitempty"`
}

const llmNotConfiguredNotice = "大模型未配置（LLM Base URL 为空），当前仅返回规则兜底分析，不会静默无回复。\n" +
	"启用方式：打开「平台设置 → 大模型配置」，填写 Base URL（DeepSeek / Ollama / 本地 OpenAI 兼容接口）、模型名并点击保存即可即时生效；API Key 加密存储于数据库，不回传明文。"

var reInlineSecret = regexp.MustCompile(`(?i)(password|passwd|token)\s*[:=]\s*["']?[^\s"'\n,;]{6,}`)

// AnalyzeWorkspace 针对工作区最近失败任务/当前产物做报错分析；未配置 LLM 时给规则兜底与明确提示。
func (c *Core) AnalyzeWorkspace(ctx context.Context, workspaceID uint, question, taskID string) (WorkspaceAnalysis, error) {
	w, err := c.GetWorkspace(workspaceID)
	if err != nil {
		return WorkspaceAnalysis{}, err
	}
	errText, logs, files, service := c.workspaceErrorContext(workspaceID)
	if taskID != "" {
		if t, e := c.TaskDetail(taskID); e == nil {
			errText, logs = t.ErrorText, t.Logs
			taskID = t.TaskID
		}
	}
	if strings.TrimSpace(question) != "" {
		if errText == "" {
			errText = strings.TrimSpace(question)
		} else {
			errText += "\n用户补充：" + strings.TrimSpace(question)
		}
	}
	errText = redactSecrets(errText)
	res := WorkspaceAnalysis{WorkspaceID: workspaceID, TaskID: taskID, LLMEnabled: c.CurrentLLM().Enabled()}
	res.RuleDiagnosis = ansible.Diagnose(errText, service)
	res.Cause = firstLine(errText)
	res.Summary = res.RuleDiagnosis
	res.Suggestions = ruleSuggestions(service, errText, files)

	reply := ""
	if !res.LLMEnabled {
		res.Source = "rule"
		res.Notice = llmNotConfiguredNotice
		reply = "【规则兜底分析（大模型未配置）】\n" + res.Summary + "\n" + strings.Join(res.Suggestions, "\n") + "\n\n" + res.Notice
	} else {
		allowCleanup := w.LatestPlan != nil && w.LatestPlan.AllowCleanup
		out, err := ai.Analyze(ctx, c.CurrentLLM(), ai.AnalyzeRequest{
			WorkspaceName: w.Name, Service: service, Question: question,
			ErrorText: errText, Logs: logs, Files: files,
			EnvFacts: c.EnvFacts(workspaceID), RepoFacts: c.RepoFactsText(),
			AllowCleanup: allowCleanup,
		})
		if err != nil {
			msg := "AI 报错分析失败：" + err.Error()
			_ = c.AddChatMessage(workspaceID, "agent", msg)
			return WorkspaceAnalysis{}, errors.New(msg)
		}
		res.Source = "ai"
		res.Summary = out.Reply
		res.Cause = out.Cause
		res.Suggestions = out.Suggestions
		res.Patches = out.Patches
		res.Params = out.Params
		reply = "【AI 报错分析】\n根因：" + out.Cause + "\n" + out.Reply
		if len(out.Suggestions) > 0 {
			reply += "\n建议：\n- " + strings.Join(out.Suggestions, "\n- ")
		}
		if len(out.Patches) > 0 {
			reply += fmt.Sprintf("\n已生成 %d 份产物修正补丁，点「应用 AI 修正」即可写入左侧工作区并重跑门禁。", len(out.Patches))
		}
	}
	_ = c.AddChatMessage(workspaceID, "agent", reply)
	return res, nil
}

// ApplyAnalysis 将 AI 修正补丁与参数写入当前工作区最新产物并重跑门禁。
func (c *Core) ApplyAnalysis(workspaceID uint, patches, params map[string]string, role string) (PlanView, error) {
	w, err := c.GetWorkspace(workspaceID)
	if err != nil {
		return PlanView{}, err
	}
	if w.LatestPlan == nil {
		return PlanView{}, errors.New("当前工作区尚无产物可应用修正")
	}
	for k, v := range patches {
		if strings.Contains(k, "..") || strings.HasPrefix(k, "inventory") || strings.HasPrefix(k, "host_vars/") || strings.HasSuffix(k, ".key") {
			return PlanView{}, fmt.Errorf("禁止修改系统托管文件 %s", k)
		}
		if template.HasSecret(v) {
			return PlanView{}, fmt.Errorf("补丁 %s 含疑似明文凭据", k)
		}
	}
	for k := range patches {
		if _, exists := w.LatestPlan.Files[k]; !exists {
			return PlanView{}, fmt.Errorf("补丁目标文件 %s 不在当前产物中", k)
		}
	}
	req := UpdatePlanRequest{Files: patches}
	if len(params) > 0 {
		s := w.LatestPlan.Slots
		if s.Params == nil {
			s.Params = map[string]string{}
		}
		for k, v := range params {
			s.Params[k] = v
		}
		req.Slots = &s
	}
	pv, err := c.UpdatePlan(w.LatestPlan.ID, req, role)
	if err == nil && len(params) > 0 {
		merged := map[string]string{}
		for k, v := range w.Params {
			merged[k] = v
		}
		for k, v := range params {
			merged[k] = v
		}
		_ = c.DB.Model(&model.Workspace{}).Where("id = ?", workspaceID).Update("params_json", marshal(merged)).Error
	}
	return pv, err
}

func ruleSuggestions(service, errText string, files map[string]string) []string {
	out := []string{}
	if strings.Contains(errText, "UNREACHABLE") || strings.Contains(errText, "Permission denied (publickey,password)") {
		out = append(out, "SSH 认证或连通性失败：请先在「采集服务器环境」中填写正确的账号/密码或私钥并重新探测，再执行部署；未通过探测前不要反复重跑 playbook")
	} else if strings.Contains(errText, "permission denied") || strings.Contains(errText, "Permission denied") {
		out = append(out, "检查目标机执行用户权限与目录属主；必要时在 playbook 中使用 become: true")
	}
	if strings.Contains(errText, "repodata/repomd.xml") || strings.Contains(errText, "No more mirrors") || strings.Contains(errText, "Cannot assign requested address") {
		out = append(out, "系统 yum 源不可达或 IPv6 解析异常：执行「采集服务器环境」核对源状态；外网不通时改用平台软件仓库回灌匹配 rpm，或在 /etc/yum.conf 设置 ip_resolve=4")
	}
	if strings.Contains(errText, "not found in") && strings.Contains(errText, "handler") {
		out = append(out, "notify 引用的 handler 未定义：在 playbook handlers 或 roles/<服务>/handlers/main.yml 中补齐同名处理器")
	}
	if strings.Contains(errText, "版本") || strings.Contains(errText, "version") {
		out = append(out, "核对软件仓库 catalog 是否存在匹配版本/架构的 rpm，或检查官方 yum 源可达性")
	}
	if strings.Contains(errText, "handler") || strings.Contains(errText, "notify") {
		out = append(out, "核对 notify 名称与 handlers 任务名称是否完全一致")
	}
	if strings.Contains(errText, "syntax") || strings.Contains(errText, "unqueue") || strings.Contains(errText, "unsafe") {
		out = append(out, "检查 Jinja 表达式是否被 Ansible 2.14 判为 unsafe，避免在 when/assert 中把变量再包一层引号")
	}
	if len(files) > 0 && strings.Contains(errText, "nginx -t") {
		out = append(out, "检查 templates 中 log_format 是否先于 access_log 定义，以及证书路径是否存在")
	}
	if len(out) == 0 {
		out = append(out, "核对左侧产物中的版本、端口、目标节点与依赖安装任务；配置大模型后可获取针对日志的精确修正补丁")
	}
	return out
}

func redactSecrets(s string) string {
	return reInlineSecret.ReplaceAllString(s, "$1=***")
}
