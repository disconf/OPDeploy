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

	"opdeploy/internal/config"
	"opdeploy/internal/core"
	"opdeploy/internal/store"

	"github.com/gin-gonic/gin"
)

// fakeAnsibleJSON 仅在测试桩中输出，用于验证 JSON callback 解析与双通道判定。
const fakeAnsibleJSON = `{"plays":[{"tasks":[{"task":{"name":"① 依赖安装 - 安装基础工具"},"hosts":{"h":{"changed":false}}},{"task":{"name":"⑤ 存活性检查 - HTTP 端口探针（双通道判定）"},"hosts":{"h":{"changed":false}}}]}],"stats":{"h":{"ok":2,"failures":0}}}`

// fakeAnsibleBat 跨平台（Windows）执行桩，不伪造产品行为，仅用于自动化测试。
func fakeAnsibleBat(outPath string) string {
	return "@echo off\r\npython -c \"import sys;sys.stdout.buffer.write(open(r'" + outPath + "','rb').read())\"\r\n"
}

func setup(t *testing.T) (*gin.Engine, *core.Core) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{
		DBDriver: "sqlite", DatabaseDSN: filepath.Join(dir, "test.db"),
		RepoRoot: filepath.Join(dir, "repo"), CertRoot: filepath.Join(dir, "certs"),
		VaultKey: "test-master-key",
	}
	db, err := store.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	c := core.New(db, cfg)
	return NewRouter(c, cfg), c
}

func post(t *testing.T, r http.Handler, path string, body any, role, env string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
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

func get(t *testing.T, r http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestPlanParseAndGateWithoutAnsible(t *testing.T) {
	r, _ := setup(t)
	w := post(t, r, "/api/v1/plan", map[string]string{
		"prompt": "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器，要实现反向代理和静态页面还有 SSL 配置",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("plan status=%d body=%s", w.Code, w.Body.String())
	}
	var p core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if p.Slots.Service != "nginx" || p.Slots.Version != "1.27.2" || p.Slots.Target != "192.168.1.2" || p.Slots.Mode != "pkg" {
		t.Fatalf("slots mismatch: %+v", p.Slots)
	}
	if strings.Join(p.Slots.Features, ",") != "反向代理,静态页面,SSL" {
		t.Fatalf("features mismatch: %+v", p.Slots.Features)
	}
	if len(p.Files) != 5 {
		t.Fatalf("files=%d", len(p.Files))
	}
	pb := p.Files["playbook.yml"]
	for _, kw := range []string{"① 依赖安装", "② 安装部署", "③ 配置文件下发", "④ 部署状态检查", "⑤ 存活性检查", "⑥ 启动/停止/重载", "⑦ 日志输出位置", "uname -m", "sha256sum", "uri:"} {
		if !strings.Contains(pb, kw) {
			t.Fatalf("playbook missing %s", kw)
		}
	}
	conf := p.Files["roles/nginx/templates/nginx.conf.j2"]
	for _, kw := range []string{"proxy_pass", "root   {{ nginx_static_root }}", "listen       {{ nginx_ssl_port }} ssl"} {
		if !strings.Contains(conf, kw) {
			t.Fatalf("nginx.conf.j2 missing %s", kw)
		}
	}
	if p.Gate.PassAll {
		t.Fatal("expected gate fail when ansible-playbook absent")
	}
	// 门禁未过时禁止核对与执行
	if w := post(t, r, "/api/v1/plan/1/review", map[string]any{}, "engineer", "staging"); w.Code != 400 {
		t.Fatalf("review should be blocked, got %d", w.Code)
	}
	if w := post(t, r, "/api/v1/deploy", map[string]any{"plan_id": 1}, "engineer", "staging"); w.Code != 400 {
		t.Fatalf("deploy should be blocked, got %d", w.Code)
	}
}

func TestFullLoopWithAnsibleStub(t *testing.T) {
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
	r, c := setup(t)

	// 1. 解析与门禁
	w := post(t, r, "/api/v1/plan", map[string]string{
		"prompt": "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器，要实现反向代理和静态页面还有 SSL 配置",
	}, "engineer", "staging")
	var p core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if !p.Gate.PassAll {
		t.Fatalf("expected gate pass with stub: %+v", p.Gate.Checks)
	}
	// 2. 人工核对
	w = post(t, r, "/api/v1/plan/1/review", map[string]any{}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("review=%d %s", w.Code, w.Body.String())
	}
	// 3. 生产未二次确认 → 拒绝
	w = post(t, r, "/api/v1/deploy", map[string]any{"plan_id": 1}, "engineer", "prod")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "二次确认") {
		t.Fatalf("prod confirm not enforced: %d %s", w.Code, w.Body.String())
	}
	// 4. 审计只读 → 拒绝
	w = post(t, r, "/api/v1/deploy", map[string]any{"plan_id": 1, "env": "prod", "confirm_prod": true}, "auditor", "prod")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "只读") {
		t.Fatalf("auditor guard failed: %d %s", w.Code, w.Body.String())
	}
	// 5. 正常执行 → 双通道成功 → 服务列表 + 部署包
	w = post(t, r, "/api/v1/deploy", map[string]any{"plan_id": 1}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("deploy=%d %s", w.Code, w.Body.String())
	}
	var task core.TaskView
	_ = json.Unmarshal(w.Body.Bytes(), &task)
	if task.Status != "SUCCESS" || !task.ProbeOK || task.ExitCode != 0 {
		t.Fatalf("task not success: %+v", task)
	}
	svcs, _ := c.ListServices()
	bundles, _ := c.ListBundles()
	if len(svcs) != 1 || len(bundles) != 1 || svcs[0].Status != "运行中" {
		t.Fatalf("services=%d bundles=%d", len(svcs), len(bundles))
	}
	// 6. 在线改配置 + 失败自动回滚
	bad := "server { listen ; }"
	w = post(t, r, "/api/v1/services/1/config/push", map[string]string{"config_text": bad}, "engineer", "staging")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "自动回滚") {
		t.Fatalf("rollback failed: %d %s", w.Code, w.Body.String())
	}
	detail, _ := c.ServiceDetail(1)
	if detail.Status != "已回滚" || strings.Contains(detail.ConfigText, "listen ;") {
		t.Fatalf("config not rolled back: %+v", detail)
	}
	// 7. 制品回灌去重与 sha256 校验
	sha := strings.Repeat("a", 64)
	body := map[string]any{"name": "nginx", "version": "1.28.0", "arch": "arm64", "kind": "pkg", "sha256": sha, "source": "public_backfill"}
	if w = post(t, r, "/api/v1/repo/import", body, "engineer", "staging"); w.Code != 200 {
		t.Fatalf("import=%d %s", w.Code, w.Body.String())
	}
	if w = post(t, r, "/api/v1/repo/import", body, "engineer", "staging"); w.Code != 400 {
		t.Fatalf("duplicate import should fail: %d", w.Code)
	}
	state, _ := c.Readiness("nginx", "1.28.0", "arm64")
	if state != "ready" {
		t.Fatalf("readiness=%s", state)
	}
	state, _ = c.Readiness("nginx", "1.28.0", "x86_64")
	if state != "missing_arch" {
		t.Fatalf("readiness missing_arch=%s", state)
	}
	// 8. 资源池 IP 去重
	host := []map[string]any{{"ip": "192.168.1.2", "name": "arm-node-01", "arch": "arm64", "cpu": 16, "mem_gb": 32, "source": "Excel", "cred_ref": "vault:arm-node-01"}}
	if w = post(t, r, "/api/v1/hosts/import", host, "engineer", "staging"); w.Code != 200 {
		t.Fatalf("host import=%d %s", w.Code, w.Body.String())
	}
	if w = post(t, r, "/api/v1/hosts/import", host, "engineer", "staging"); w.Code != 200 {
		t.Fatalf("host dedup=%d", w.Code)
	}
	hosts, _ := c.ListHosts()
	if len(hosts) != 1 {
		t.Fatalf("hosts=%d", len(hosts))
	}
	// 9. 明文口令阻断
	w = post(t, r, "/api/v1/plan", map[string]string{"prompt": "部署 nginx 1.27.2 到 192.168.1.2，密码是 root123"}, "engineer", "staging")
	var blocked core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &blocked)
	if len(blocked.Blocked) == 0 || len(blocked.Files) != 0 {
		t.Fatalf("plaintext password not blocked: %+v", blocked)
	}
	// 10. GET 契约与 MCP 声明
	for _, path := range []string{"/api/v1/health", "/api/v1/services", "/api/v1/bundles", "/api/v1/repo", "/api/v1/hosts", "/api/v1/audit", "/api/v1/mcp/tools", "/api/v1/certs"} {
		if w := get(t, r, path); w.Code != 200 {
			t.Fatalf("GET %s = %d", path, w.Code)
		}
	}
}

func TestArtifactSourceAndManualEdit(t *testing.T) {
	r, c := setup(t)
	// 1. 仓库无匹配 rpm → 公网官方源 + 系统源兜底，且含依赖安装
	w := post(t, r, "/api/v1/plan", map[string]string{
		"prompt": "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器，要实现反向代理和静态页面还有 SSL 配置",
	}, "engineer", "staging")
	var p core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if p.ArtifactPlan.Source != "public_rpm" {
		t.Fatalf("expected public_rpm, got %+v", p.ArtifactPlan)
	}
	pb := p.Files["playbook.yml"]
	for _, kw := range []string{"安装基础工具", "yum_repository", "nginx-official", "[系统源] 兜底安装", "nginx_dependencies"} {
		if !strings.Contains(pb, kw) {
			t.Fatalf("playbook missing %s", kw)
		}
	}
	// 2. 人工修改参数（目标 IP、版本、端口、制品来源）→ 重新编译并重算门禁
	slots := p.Slots
	slots.Target = "172.28.68.53"
	slots.Version = "1.28.0"
	slots.Ports = []int{8080}
	slots.ArtifactSource = "yum"
	slots.SSHUser = "root"
	slots.SSHPort = 2222
	w = post(t, r, "/api/v1/plan/1/update", map[string]any{"slots": slots}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("update=%d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	defaults := p.Files["roles/nginx/defaults/main.yml"]
	for _, kw := range []string{`nginx_version: "1.28.0"`, `nginx_artifact_source: "yum"`, "nginx_http_port: 8080"} {
		if !strings.Contains(defaults, kw) {
			t.Fatalf("defaults missing %s: %s", kw, defaults)
		}
	}
	if p.Slots.Target != "172.28.68.53" || p.Reviewed {
		t.Fatalf("manual edit not reflected: %+v", p.Slots)
	}
	// 3. 直接编辑产物文件 → 同步槽位
	edited := strings.Replace(defaults, `nginx_version: "1.28.0"`, `nginx_version: "1.27.3"`, 1)
	w = post(t, r, "/api/v1/plan/1/update", map[string]any{
		"files": map[string]string{"roles/nginx/defaults/main.yml": edited},
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("update file=%d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if p.Slots.Version != "1.27.3" {
		t.Fatalf("syncSlotsFromDefaults failed: %+v", p.Slots)
	}
	// 4. 仓库有匹配 rpm → local_repo，sha256 取自 catalog
	sha := strings.Repeat("b", 64)
	w = post(t, r, "/api/v1/repo/import", map[string]any{
		"name": "nginx", "version": "1.28.0", "arch": "x86_64", "kind": "pkg",
		"path": "/opt/opdeploy-repo/pkg/nginx/1.28.0/x86_64/nginx-1.28.0-1.el7.ngx.x86_64.rpm",
		"sha256": sha, "source": "public_backfill",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("import=%d %s", w.Code, w.Body.String())
	}
	slots.Version = "1.28.0"
	slots.ArtifactSource = "auto"
	w = post(t, r, "/api/v1/plan/1/update", map[string]any{"slots": slots}, "engineer", "staging")
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if p.ArtifactPlan.Source != "local_repo" || p.ArtifactPlan.SHA256 != sha {
		t.Fatalf("expected local_repo with catalog sha, got %+v", p.ArtifactPlan)
	}
	if !strings.Contains(p.Files["roles/nginx/defaults/main.yml"], sha) {
		t.Fatal("catalog sha256 not written into defaults/main.yml")
	}
	// 5. 审计只读不可改产物
	if w = post(t, r, "/api/v1/plan/1/update", map[string]any{"slots": slots}, "auditor", "staging"); w.Code != 400 {
		t.Fatalf("auditor update should fail: %d", w.Code)
	}
	_ = c
}

func TestDeployWithInlineSSHCred(t *testing.T) {
	binDir := t.TempDir()
	outPath := filepath.Join(binDir, "out.json")
	envPath := filepath.Join(binDir, "env.txt")
	stub := filepath.Join(binDir, "ansible-playbook.bat")
	body := "@echo off\r\npython -c \"import sys;sys.stdout.buffer.write(open(r'" + outPath + "','rb').read())\"\r\n" +
		"echo %OPDEPLOY_SSH_PASSWORD%>\"" + envPath + "\"\r\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, []byte(fakeAnsibleJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPDEPLOY_ANSIBLE_BIN", stub)
	r, c := setup(t)
	w := post(t, r, "/api/v1/plan", map[string]string{
		"prompt": "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w = post(t, r, "/api/v1/plan/1/review", map[string]any{}, "engineer", "staging"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	secret := "TestSecret@2026!"
	w = post(t, r, "/api/v1/deploy", map[string]any{
		"plan_id": 1,
		"ssh": map[string]any{"target": "172.28.68.53", "port": 22, "user": "root", "password": secret},
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("deploy=%d %s", w.Code, w.Body.String())
	}
	envVal, _ := os.ReadFile(envPath)
	if strings.TrimSpace(string(envVal)) != secret {
		t.Fatalf("password not injected via env: %q", string(envVal))
	}
	if strings.Contains(w.Body.String(), secret) {
		t.Fatal("password leaked in HTTP response")
	}
	_ = filepath.Walk(filepath.Join(c.Cfg.RepoRoot, "work"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Name() != "inventory" {
			return nil
		}
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), secret) {
			t.Fatal("plaintext password written to inventory: " + path)
		}
		if !strings.Contains(string(b), "172.28.68.53") || !strings.Contains(string(b), "lookup('env'") {
			t.Fatalf("inventory missing target/env lookup: %s", string(b))
		}
		return nil
	})
}
