package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opdeploy/internal/core"
	"opdeploy/internal/model"
	"opdeploy/internal/probe"
)

func withAnsibleStub(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	outPath := filepath.Join(binDir, "out.json")
	stub := filepath.Join(binDir, "ansible-playbook.bat")
	if err := os.WriteFile(stub, []byte(fakeAnsibleBat(outPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, []byte(fakeAnsibleJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPDEPLOY_ANSIBLE_BIN", stub)
}

func readyPlan(t *testing.T, r http.Handler) {
	t.Helper()
	w := post(t, r, "/api/v1/plan", map[string]string{
		"prompt": "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器，要实现反向代理和静态页面还有 SSL 配置",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("plan=%d %s", w.Code, w.Body.String())
	}
	var p core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if !p.Gate.PassAll {
		t.Fatalf("gate should pass with stub: %+v", p.Gate.Checks)
	}
	if w = post(t, r, "/api/v1/plan/1/review", map[string]any{}, "engineer", "staging"); w.Code != 200 {
		t.Fatalf("review=%d %s", w.Code, w.Body.String())
	}
}

// 回归：旧版把 g.Request.Context() 一路传给 exec.CommandContext，
// 客户端/Nginx 断连即 SIGKILL ansible-playbook（线上表现为 504/505 + rc=-1 + 日志截断）。
func TestDeploySurvivesCanceledHTTPContext(t *testing.T) {
	withAnsibleStub(t)
	r, _ := setup(t)
	readyPlan(t, r)

	b, _ := json.Marshal(map[string]any{"plan_id": 1})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deploy", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-OPDeploy-Role", "engineer")
	ctx, cancel := context.WithCancel(context.Background())
	req = req.WithContext(ctx)
	cancel() // 模拟反向代理超时 / 浏览器关闭

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("deploy=%d %s", w.Code, w.Body.String())
	}
	var tv core.TaskView
	_ = json.Unmarshal(w.Body.Bytes(), &tv)
	if tv.Status != "SUCCESS" || tv.ExitCode != 0 || !tv.ProbeOK {
		t.Fatalf("HTTP 上下文取消不应影响远程执行，结果=%+v，body=%s", tv, w.Body.String())
	}
}

// 线上已存的历史坏快照：探测剧本成功（RECAP failed=0）但事实未解析，
// Error 里被填成 PLAY RECAP 文本、Reachable=false，曾导致部署被误阻断。
func TestStaleProbeSnapshotWithRecapDoesNotBlockDeploy(t *testing.T) {
	withAnsibleStub(t)
	r, c := setup(t)
	readyPlan(t, r)

	ws := model.Workspace{Name: "env-test", Service: "nginx", Architecture: "standalone"}
	if err := c.DB.Create(&ws).Error; err != nil {
		t.Fatal(err)
	}
	if err := c.DB.Model(&model.Plan{}).Where("id = 1").Update("workspace_id", ws.ID).Error; err != nil {
		t.Fatal(err)
	}
	bad := probe.EnvSnapshot{
		CollectedAt: time.Now().UTC(),
		Hosts: []probe.HostEnv{{
			IP: "192.168.1.2", Reachable: false, FactsParsed: false,
			Error: "| PLAY RECAP *** | 192.168.1.2 : ok=20 changed=0 unreachable=0 failed=0 skipped=0 rescued=0 ignored=0",
		}},
	}
	if err := c.SaveProbeSnapshot(ws.ID, bad, "engineer"); err != nil {
		t.Fatal(err)
	}
	w := post(t, r, "/api/v1/deploy", map[string]any{"plan_id": 1}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("RECAP text must not block deploy: %d %s", w.Code, w.Body.String())
	}
	var tv core.TaskView
	_ = json.Unmarshal(w.Body.Bytes(), &tv)
	if tv.Status != "SUCCESS" {
		t.Fatalf("deploy should succeed: %+v", tv)
	}
}

// 异步入口：立即返回 202 + task_id，后台执行，前端轮询可拿到实时日志与终态。
func TestDeployAsyncPollingAndCancel(t *testing.T) {
	withAnsibleStub(t)
	r, c := setup(t)
	readyPlan(t, r)

	w := post(t, r, "/api/v1/deploy/async", map[string]any{"plan_id": 1}, "engineer", "staging")
	if w.Code != http.StatusAccepted {
		t.Fatalf("async deploy=%d %s", w.Code, w.Body.String())
	}
	var ack struct {
		TaskID  string `json:"task_id"`
		Status  string `json:"status"`
		PollURL string `json:"poll_url"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ack)
	if ack.TaskID == "" || ack.Status != "RUNNING" || ack.PollURL == "" {
		t.Fatalf("bad ack: %+v", ack)
	}

	var tv core.TaskView
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		lw := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+ack.TaskID+"/logs", nil)
		r.ServeHTTP(lw, req)
		if err := json.Unmarshal(lw.Body.Bytes(), &tv); err != nil {
			t.Fatalf("bad log response: %v %s", err, lw.Body.String())
		}
		if tv.Status != "RUNNING" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if tv.Status != "SUCCESS" {
		t.Fatalf("async task did not reach SUCCESS: %+v", tv)
	}
	if len(tv.Logs) == 0 {
		t.Fatal("轮询未拿到实时日志")
	}
	// 终态写库与 commitSuccess 在后台协程里先后完成，等待最终一致
	var svcs, bundles int
	commitDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(commitDeadline) {
		s, _ := c.ListServices()
		b, _ := c.ListBundles()
		svcs, bundles = len(s), len(b)
		if svcs == 1 && bundles == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if svcs != 1 || bundles != 1 {
		t.Fatalf("异步成功未入库 services=%d bundles=%d", svcs, bundles)
	}
	// 已结束的任务不可再取消
	if cw := post(t, r, "/api/v1/tasks/"+ack.TaskID+"/cancel", map[string]any{}, "engineer", "staging"); cw.Code != 400 {
		t.Fatalf("cancel on finished task should be rejected, got %d %s", cw.Code, cw.Body.String())
	}
}
