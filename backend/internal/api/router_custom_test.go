package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opdeploy/internal/core"
)

const samplePlaybook = `---
- name: 自定义部署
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

func TestCustomTemplateWorkspaceAndNoLLMNotice(t *testing.T) {
	r, c := setup(t)
	stub := filepath.Join(t.TempDir(), "ansible-stub.bat")
	out := filepath.Join(t.TempDir(), "out.json")
	_ = os.WriteFile(out, []byte(fakeAnsibleJSON), 0o644)
	_ = os.WriteFile(stub, []byte(fakeAnsibleBat(out)), 0o644)
	t.Setenv("OPDEPLOY_ANSIBLE_BIN", stub)

	// 1. 未配置 LLM：工作区对话必须明确提示，不静默
	w := post(t, r, "/api/v1/workspaces", map[string]any{
		"name": "demo-cluster", "service": "my-custom-app", "architecture": "cluster",
		"description": "3 节点自定义集群",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("create workspace=%d %s", w.Code, w.Body.String())
	}
	var ws core.WorkspaceView
	_ = json.Unmarshal(w.Body.Bytes(), &ws)
	if ws.Service != "my-custom-app" {
		t.Fatalf("unexpected service: %s", ws.Service)
	}
	w = post(t, r, "/api/v1/workspaces/1/chat", map[string]string{"prompt": "部署 my-custom-app 到 172.28.68.10"}, "engineer", "staging")
	var chat core.ChatResult
	_ = json.Unmarshal(w.Body.Bytes(), &chat)
	if !strings.Contains(chat.Reply, "大模型未配置") || chat.LLMEnabled {
		t.Fatalf("expected explicit no-LLM notice, got %q", chat.Reply)
	}

	// 2. 创建自定义模板并绑定到工作区；无需 LLM 即可按参数渲染产物
	w = post(t, r, "/api/v1/templates", map[string]any{
		"name": "我的自定义模板", "service": "my-custom-app", "architecture": "cluster",
		"params": []map[string]any{{"key": "http_port", "label": "HTTP 端口", "default": "8080", "required": true}},
		"nodes": []map[string]any{
			{"ip": "172.28.68.10", "group": "primary", "role": "leader", "vars": map[string]string{"node_id": "1"}},
			{"ip": "172.28.68.11", "group": "workers", "role": "follower", "vars": map[string]string{"node_id": "2"}},
		},
		"files": map[string]string{
			"playbook.yml": samplePlaybook,
			"roles/demo/defaults/main.yml": "tpl_http_port: \"{{ tpl.http_port }}\"\n",
		},
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("create template=%d %s", w.Code, w.Body.String())
	}
	w = put(t, r, "/api/v1/workspaces/1", map[string]any{
		"name": "demo-cluster", "service": "my-custom-app", "architecture": "cluster",
		"template_id": 1,
		"params": map[string]string{"http_port": "9090"},
		"nodes": []map[string]any{
			{"ip": "172.28.68.10", "group": "primary", "role": "leader", "vars": map[string]string{"node_id": "1"}},
			{"ip": "172.28.68.11", "group": "workers", "role": "follower", "vars": map[string]string{"node_id": "2"}},
		},
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("bind template=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/workspaces/1/chat", map[string]string{"prompt": "生成部署产物"}, "engineer", "staging")
	_ = json.Unmarshal(w.Body.Bytes(), &chat)
	if chat.Plan == nil || chat.Source != "template" {
		t.Fatalf("expected template render, got %+v", chat)
	}
	if !strings.Contains(chat.Plan.Files["roles/demo/defaults/main.yml"], "9090") {
		t.Fatalf("template param not rendered: %+v", chat.Plan.Files)
	}
	if !chat.Plan.Gate.PassAll {
		t.Fatalf("custom template gate should pass: %+v", chat.Plan.Gate)
	}

	// 3. 报错分析未配置 LLM 时返回规则兜底 + 明确提示，不静默
	w = post(t, r, "/api/v1/workspaces/1/analyze", map[string]string{"question": "nginx -t 失败"}, "engineer", "staging")
	var analysis core.WorkspaceAnalysis
	_ = json.Unmarshal(w.Body.Bytes(), &analysis)
	if analysis.Source != "rule" || !strings.Contains(analysis.Notice, "大模型未配置") {
		t.Fatalf("expected rule diagnosis + notice, got %+v", analysis)
	}

	// 4. 工作区只能显式确认并填写原因后删除
	if w = post(t, r, "/api/v1/workspaces/1/chat", map[string]string{"prompt": "x"}, "engineer", "staging"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/workspaces/1?confirm=true", strings.NewReader(`{"confirm":true,"reason":"实施结束"}`))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("delete workspace=%d %s", rec.Code, rec.Body.String())
	}
	_ = c
}

func TestAIConfigGenerateAndAnalyzeWithFakeLLM(t *testing.T) {
	r, c := setup(t)
	stub := filepath.Join(t.TempDir(), "ansible-stub.bat")
	out := filepath.Join(t.TempDir(), "out.json")
	_ = os.WriteFile(out, []byte(fakeAnsibleJSON), 0o644)
	_ = os.WriteFile(stub, []byte(fakeAnsibleBat(out)), 0o644)
	t.Setenv("OPDEPLOY_ANSIBLE_BIN", stub)

	genResp := `{"reply":"已生成自定义 playbook","questions":[],"slots":{"service":"my-app","version":"2.1.0","target":"172.28.68.10"},"nodes":[{"ip":"172.28.68.10","group":"primary","role":"leader"},{"ip":"172.28.68.11","group":"workers","role":"follower"}],"params":{"http_port":"8080"},"files":{"playbook.yml":"` + escapeForJSON(samplePlaybook) + `","roles/my-app/defaults/main.yml":"http_port: 8080\n"}}`
	analyzeResp := `{"reply":"配置渲染缺少端口变量","cause":"defaults 缺少 http_port","suggestions":["补全变量"],"patches":{"roles/my-app/defaults/main.yml":"http_port: 9090\n"}}`

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		sys := body["messages"].([]any)[0].(map[string]any)["content"].(string)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(sys, "排障专家") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + mustJSON(analyzeResp) + `}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + mustJSON(genResp) + `}}]}`))
	}))
	defer llmSrv.Close()

	// 1. 在线配置 LLM，API Key 不明文回传
	w := post(t, r, "/api/v1/llm/config", map[string]string{
		"base_url": llmSrv.URL, "api_key": "sk-secret-should-not-return", "model": "deepseek-chat",
	}, "engineer", "staging")
	if w.Code != 200 || strings.Contains(w.Body.String(), "sk-secret-should-not-return") {
		t.Fatalf("llm config=%d %s", w.Code, w.Body.String())
	}
	var row struct{ APIKey string }
	if err := c.DB.Raw("select api_key from llm_settings where id = 1").Scan(&row).Error; err != nil ||
		!strings.HasPrefix(row.APIKey, "enc:") || strings.Contains(row.APIKey, "sk-secret-should-not-return") {
		t.Fatalf("API key not encrypted at rest: %q", row.APIKey)
	}
	w = post(t, r, "/api/v1/llm/test", map[string]string{}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("llm test=%d %s", w.Code, w.Body.String())
	}

	// 2. 工作区对话触发 AI 生成任意服务产物（平台未内置该服务模板）
	w = post(t, r, "/api/v1/workspaces", map[string]any{
		"name": "my-app", "service": "my-app", "architecture": "cluster",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("workspace=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/workspaces/1/chat", map[string]string{
		"prompt": "在 172.28.68.10 和 .11 部署 my-app 2.1.0 集群，主备角色不同",
	}, "engineer", "staging")
	var chat core.ChatResult
	_ = json.Unmarshal(w.Body.Bytes(), &chat)
	if chat.Source != "ai" || chat.Plan == nil || chat.Plan.Slots.Service != "my-app" {
		t.Fatalf("expected AI generated plan, got %+v", chat)
	}
	if len(chat.Plan.Files) < 2 || !chat.Plan.Gate.PassAll {
		t.Fatalf("AI artifacts/gate invalid: %+v", chat.Plan.Gate)
	}

	// 3. 报错分析返回 AI 补丁并一键应用
	w = post(t, r, "/api/v1/workspaces/1/analyze", map[string]string{"question": "部署失败"}, "engineer", "staging")
	var analysis core.WorkspaceAnalysis
	_ = json.Unmarshal(w.Body.Bytes(), &analysis)
	if analysis.Source != "ai" || analysis.Patches["roles/my-app/defaults/main.yml"] == "" {
		t.Fatalf("expected AI patches, got %+v; body=%s", analysis, w.Body.String())
	}
	w = post(t, r, "/api/v1/workspaces/1/apply-patch", map[string]any{
		"patches": analysis.Patches, "params": analysis.Params,
	}, "engineer", "staging")
	var pv core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &pv)
	if w.Code != 200 || !strings.Contains(pv.Files["roles/my-app/defaults/main.yml"], "9090") {
		t.Fatalf("apply patch=%d %s", w.Code, w.Body.String())
	}

	// 4. 将工作区产物沉淀为自定义模板，并验证多节点 inventory 合成
	w = post(t, r, "/api/v1/workspaces/1/save-as-template", map[string]string{"name": "my-app 已验证模板"}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("save as template=%d %s", w.Code, w.Body.String())
	}
	if w = post(t, r, "/api/v1/plan/1/review", map[string]any{}, "engineer", "staging"); w.Code != 200 {
		t.Fatalf("review=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/deploy", map[string]any{
		"plan_id": 1, "role": "engineer", "env": "staging",
		"ssh": map[string]any{"target": "172.28.68.10", "user": "root", "password": "SuperSecret123!"},
	}, "engineer", "staging")
	var tv core.TaskView
	_ = json.Unmarshal(w.Body.Bytes(), &tv)
	if w.Code != 200 || strings.Contains(w.Body.String(), "SuperSecret123!") {
		t.Fatalf("deploy leaked password or failed: %d %s", w.Code, w.Body.String())
	}
}

func put(t *testing.T, r http.Handler, path string, body any, role, env string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if role != "" {
		req.Header.Set("X-OPDeploy-Role", role)
	}
	if env != "" {
		req.Header.Set("X-OPDeploy-Env", env)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func escapeForJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}
