package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"opdeploy/internal/core"
	"opdeploy/internal/model"
)

const testNGINXSourceURL = "http://172.28.68.53:8081/pkg/src/nginx/1.30.0/src/nginx-1.30.0.tar.gz"

// 仓库真实地址与制品清单由平台自动注入，用户只需说名字/版本/架构，AI 不再追问仓库地址。
func TestRepoFactsAutoDiscovered(t *testing.T) {
	r, c := setup(t)
	c.Cfg.RepoBaseURL = "http://172.28.68.53:8081"
	if err := c.DB.Create(&model.Artifact{
		Name: "nginx", Version: "1.30.0", Arch: "src", Format: "tar.gz", Kind: "source",
		OS: "any", Path: "pkg/src/nginx/1.30.0/src/nginx-1.30.0.tar.gz",
		SHA256: strings.Repeat("a", 64), UploadMode: "upload",
	}).Error; err != nil {
		t.Fatal(err)
	}
	w := get(t, r, "/api/v1/repo/facts")
	if w.Code != 200 {
		t.Fatalf("repo facts status=%d body=%s", w.Code, w.Body.String())
	}
	var f core.RepoFacts
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.BaseURL != "http://172.28.68.53:8081" || f.Count != 1 || len(f.Items) != 1 {
		t.Fatalf("unexpected facts: %+v", f)
	}
	if f.Items[0].URL != testNGINXSourceURL {
		t.Fatalf("artifact url mismatch: %s", f.Items[0].URL)
	}
	text := c.RepoFactsText()
	for _, kw := range []string{
		"仓库根地址（目标机可访问）：http://172.28.68.53:8081",
		testNGINXSourceURL, "name=nginx version=1.30.0 arch=src",
		"不得自拟、猜测或占位", "不要求 repodata/createrepo", "不得在 questions 中向用户索要仓库 IP/端口/路径",
	} {
		if !strings.Contains(text, kw) {
			t.Fatalf("repo facts text missing %q", kw)
		}
	}
}

// allow_cleanup 默认 false，显式 true 才持久化到 Plan 并放行 G7。
func TestAllowCleanupExplicitOnly(t *testing.T) {
	r, c := setup(t)
	prompt := "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器"
	w := post(t, r, "/api/v1/plan", map[string]any{"prompt": prompt}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("plan status=%d body=%s", w.Code, w.Body.String())
	}
	var p core.PlanView
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if p.AllowCleanup {
		t.Fatal("allow_cleanup must default to false")
	}
	// 默认门禁中 G7 存在且通过（starter 产物不含破坏性清理）
	if len(p.Gate.Checks) != 7 {
		t.Fatalf("expected 7 gate checks, got %d", len(p.Gate.Checks))
	}
	w2 := post(t, r, "/api/v1/plan", map[string]any{"prompt": prompt, "allow_cleanup": true}, "engineer", "staging")
	if w2.Code != 200 {
		t.Fatalf("plan status=%d body=%s", w2.Code, w2.Body.String())
	}
	var p2 core.PlanView
	_ = json.Unmarshal(w2.Body.Bytes(), &p2)
	if !p2.AllowCleanup {
		t.Fatal("explicit allow_cleanup not persisted into Plan")
	}
	if _, err := c.CreateWorkspace(core.WorkspaceRequest{Name: "cleanup-ws", Service: "nginx"}, "engineer"); err != nil {
		t.Fatal(err)
	}
	res, err := c.Chat(context.Background(), 1, prompt, "engineer", "staging", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Plan == nil || !res.Plan.AllowCleanup {
		t.Fatalf("chat did not propagate allow_cleanup: %+v", res.Plan)
	}
}
