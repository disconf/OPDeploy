package api

import (
	"encoding/json"
	"strings"
	"testing"

	"opdeploy/internal/core"
)

// 部署成功后服务档案自动成为可操作的 CMDB 记录：命令、配置路径、部署任务、操作审计。
func TestServiceCMDBAndActions(t *testing.T) {
	withAnsibleStub(t)
	r, c := setup(t)
	readyPlan(t, r)

	w := post(t, r, "/api/v1/deploy", map[string]any{"plan_id": 1}, "engineer", "staging")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "SUCCESS") {
		t.Fatalf("deploy=%d %s", w.Code, w.Body.String())
	}
	svcs, _ := c.ListServices()
	if len(svcs) != 1 {
		t.Fatalf("services=%d", len(svcs))
	}
	svc := svcs[0]
	if svc.Name != "nginx" || svc.Version != "1.27.2" || svc.Target != "192.168.1.2" {
		t.Fatalf("cmdb identity wrong: %+v", svc)
	}
	for name, cmd := range map[string]string{
		"start": svc.StartCmd, "stop": svc.StopCmd,
		"restart": svc.RestartCmd, "status": svc.StatusCmd,
	} {
		if cmd == "" {
			t.Errorf("%s cmd missing", name)
		}
		if err := core.ValidateServiceCommand(cmd); err != nil {
			t.Errorf("%s cmd unsafe: %v", name, err)
		}
	}
	if svc.TaskID == "" || svc.ConfigPath == "" || svc.InstallPath == "" {
		t.Errorf("cmdb paths/task missing: %+v", svc)
	}

	// 必须提供用户名密码
	w = post(t, r, "/api/v1/services/1/action", map[string]any{"action": "start"}, "engineer", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "用户名") {
		t.Fatalf("credential guard failed: %d %s", w.Code, w.Body.String())
	}
	cred := map[string]any{"user": "root", "password": "s3cr3t", "port": 22}
	w = post(t, r, "/api/v1/services/1/action", map[string]any{"action": "drop", "ssh": cred}, "engineer", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "不支持的操作") {
		t.Fatalf("action whitelist failed: %d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/services/1/action", map[string]any{"action": "start", "ssh": cred}, "auditor", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "只读") {
		t.Fatalf("auditor guard failed: %d %s", w.Code, w.Body.String())
	}

	// 合法状态检查：执行档案中的命令并留痕
	w = post(t, r, "/api/v1/services/1/action", map[string]any{"action": "status", "ssh": cred}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("action=%d %s", w.Code, w.Body.String())
	}
	var res core.ServiceActionResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Command != svc.StatusCmd || res.ExitCode != 0 || res.InstanceID != svc.InstanceID {
		t.Fatalf("action result wrong: %+v", res)
	}
	if strings.Contains(w.Body.String(), "s3cr3t") {
		t.Fatal("password leaked into response")
	}
	detail, _ := c.ServiceDetail(1)
	if detail.LastAction != "status" || detail.LastActionBy != "engineer" || detail.LastActionAt == nil {
		t.Fatalf("last action not recorded: %+v", detail)
	}
	audit, _ := c.ListAudit()
	found := false
	for _, a := range audit {
		if a.Action == "service.status" {
			found = true
		}
	}
	if !found {
		t.Fatal("service action not audited")
	}

	// 命令编辑：拒绝注入，接受合法命令，可从部署包重新提取
	w = post(t, r, "/api/v1/services/1/commands", map[string]any{
		"start_cmd": "systemctl start nginx; rm -rf /",
	}, "engineer", "staging")
	if w.Code != 400 {
		t.Fatalf("injection should be rejected: %d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/services/1/commands", map[string]any{
		"start_cmd": "systemctl start nginx", "stop_cmd": "systemctl stop nginx",
		"config_path": "/etc/nginx/nginx.conf",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("commands update=%d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/services/1/commands/rebuild", map[string]any{}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("rebuild=%d %s", w.Code, w.Body.String())
	}
}
