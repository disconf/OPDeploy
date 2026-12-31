package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"opdeploy/internal/core"
)

func TestProbeInjectsEnvAndAISelfHeals(t *testing.T) {
	r, _ := setup(t)
	dir := t.TempDir()
	probeJSON := `{"ip":"172.28.68.54","os_family":"RedHat","os":"CentOS Linux 7 (Core)","os_version":"7.9.2009","arch":"x86_64","python_version":"Python 2.7.5","pkg_mgr":"yum","service_mgr":"systemd","selinux":"Permissive","firewall":"inactive","ipv4":["172.28.68.54"],"default_ip":"172.28.68.54","installed_raw":"1.25.3|binary","yum_repos":["base"],"ipv4_only":false,"repo_raw":"failure: repodata/repomd.xml from nginx-org: Connection timed out\nEXIT:1","platform_repo_ok":true,"outbound_ok":false,"listening_ports":["80/tcp"],"disk_free":"20G","mem_total":"3789MB"}`
	probeFile := filepath.Join(dir, "probe.json")
	_ = os.WriteFile(probeFile, []byte(probeJSON), 0o644)
	pyFile := filepath.Join(dir, "stub.py")
	py := fmt.Sprintf("import sys\np = r'%s'\nif 'probe.yml' in sys.argv:\n    sys.stdout.write('ok: [172.28.68.54] => {\"msg\": \"OPDEPLOY_PROBE_JSON:' + open(p, encoding='utf-8').read().strip() + '\"}\\n')\n", probeFile)
	_ = os.WriteFile(pyFile, []byte(py), 0o644)
	stub := filepath.Join(dir, "ansible-stub.bat")
	_ = os.WriteFile(stub, []byte(fmt.Sprintf("@echo off\r\npython \"%s\" %%*\r\n", pyFile)), 0o644)
	t.Setenv("OPDEPLOY_ANSIBLE_BIN", stub)

	goodPB := `---
- name: 部署 demo
  hosts: target
  pre_tasks:
    - name: 读取架构
      command: uname -m
      register: host_arch
      changed_when: false
    - name: 架构断言
      assert:
        that: host_arch.stdout == 'x86_64'
  tasks:
    - name: 下发配置
      copy:
        content: "ok"
        dest: /tmp/demo.conf
      notify: reload demo
    - name: 存活性检查
      uri:
        url: "http://172.28.68.54:8080/health"
      register: probe
      retries: 3
      until: probe.status == 200
  handlers:
    - name: reload demo
      systemd:
        name: demo
        state: reloaded
`
	badPB := strings.Replace(goodPB, "notify: reload demo", "notify: missing handler", 1)
	var calls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		user := body["messages"].([]any)[1].(map[string]any)["content"].(string)
		if !strings.Contains(user, "目标服务器真实环境事实") || !strings.Contains(user, "CentOS Linux 7") {
			t.Errorf("AI prompt missing collected env facts: %s", user)
		}
		n := atomic.AddInt32(&calls, 1)
		pb := badPB
		if n >= 2 {
			pb = goodPB
			if !strings.Contains(user, "自愈修正要求") || !strings.Contains(user, "missing handler") {
				t.Errorf("self-heal prompt missing gate failure: %s", user)
			}
		}
		files := map[string]string{"playbook.yml": pb}
		fb, _ := json.Marshal(files)
		resp := fmt.Sprintf(`{"reply":"已按环境事实生成","questions":[],"slots":{"service":"demo","version":"1.0.0","target":"172.28.68.54"},"files":%s}`, string(fb))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, mustJSON(resp))
	}))
	defer llmSrv.Close()

	w := post(t, r, "/api/v1/llm/config", map[string]string{
		"base_url": llmSrv.URL, "api_key": "", "model": "deepseek-chat",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("llm config=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/workspaces", map[string]any{
		"name": "env-aware", "service": "demo", "architecture": "standalone",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("workspace=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/workspaces/1/probe", map[string]any{
		"ssh": map[string]any{"target": "172.28.68.54", "user": "root", "password": "NotReturned123!"},
	}, "engineer", "staging")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "CentOS Linux 7") || strings.Contains(w.Body.String(), "NotReturned123!") {
		t.Fatalf("probe=%d %s", w.Code, w.Body.String())
	}
	w = get(t, r, "/api/v1/workspaces/1/env")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "172.28.68.54") {
		t.Fatalf("get env=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/workspaces/1/chat", map[string]string{"prompt": "部署 demo 1.0.0"}, "engineer", "staging")
	var chat core.ChatResult
	_ = json.Unmarshal(w.Body.Bytes(), &chat)
	if atomic.LoadInt32(&calls) < 2 {
		t.Fatalf("expected self-heal retry, calls=%d", calls)
	}
	if chat.Plan == nil || !chat.Plan.Gate.PassAll {
		t.Fatalf("expected self-healed passing plan, got %+v", chat)
	}
	if chat.Plan.Slots.Arch != "x86_64" || !strings.Contains(chat.Plan.Slots.OS, "CentOS") {
		t.Fatalf("slots not aligned with env: %+v", chat.Plan.Slots)
	}
}
