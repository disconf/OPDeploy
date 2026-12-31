package api

import (
	"encoding/json"
	"strings"
	"testing"

	"opdeploy/internal/core"
	"opdeploy/internal/model"
)

// 产物工作区已实施成功但平台任务未判定 SUCCESS 时，可手工登记为应用服务档案。
func TestImportServiceFromWorkspace(t *testing.T) {
	r, c := setup(t)

	// 生成一份内置产物，并补上 AI 产物常见的启停命令与路径说明文件
	w := post(t, r, "/api/v1/plan", map[string]string{
		"prompt": "部署 nginx 1.27.2 到 192.168.1.2，直接部署到服务器",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("plan=%d %s", w.Code, w.Body.String())
	}
	var p model.Plan
	if err := c.DB.First(&p, 1).Error; err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	_ = json.Unmarshal([]byte(p.FilesJSON), &files)
	files["commands.sh"] = `#!/bin/bash
PREFIX="/usr/local/nginx"
BIN="nginx"
case "$1" in
  start)
    systemctl start nginx
    ;;
  stop)
    systemctl stop nginx
    ;;
  restart)
    systemctl restart nginx
    ;;
  status)
    systemctl status nginx --no-pager
    ;;
esac`
	files["ports-and-paths.md"] = `- 主配置：/etc/nginx/nginx.conf
- 配置备份：/etc/nginx/conf.d/default.conf
- 日志：/var/log/nginx/access.log
- 安装前缀：/usr/local/nginx`
	fb, _ := json.Marshal(files)
	p.FilesJSON = string(fb)
	if err := c.DB.Save(&p).Error; err != nil {
		t.Fatal(err)
	}

	ws := model.Workspace{
		Name: "nginx部署", Service: "nginx", LatestPlanID: p.ID,
		ParamsJSON: `{"nginx_version":"1.27.2","nginx_listen_ip":"192.168.1.2","nginx_listen_port":"80"}`,
	}
	if err := c.DB.Create(&ws).Error; err != nil {
		t.Fatal(err)
	}
	p.WorkspaceID = ws.ID
	if err := c.DB.Save(&p).Error; err != nil {
		t.Fatal(err)
	}

	// 阻断：审计只读、缺少工作区、非法目标 IP
	w = post(t, r, "/api/v1/services/import", map[string]any{"workspace_id": ws.ID}, "auditor", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "只读") {
		t.Fatalf("auditor guard: %d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/services/import", map[string]any{}, "engineer", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "请选择") {
		t.Fatalf("workspace guard: %d %s", w.Code, w.Body.String())
	}
	w = post(t, r, "/api/v1/services/import", map[string]any{"workspace_id": ws.ID, "target": "not-an-ip"}, "engineer", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "IP") {
		t.Fatalf("target guard: %d %s", w.Code, w.Body.String())
	}

	w = post(t, r, "/api/v1/services/import", map[string]any{"workspace_id": ws.ID}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("import=%d %s", w.Code, w.Body.String())
	}
	var svc model.Service
	_ = json.Unmarshal(w.Body.Bytes(), &svc)
	if svc.Name != "nginx" || svc.Version != "1.27.2" || svc.Target != "192.168.1.2" {
		t.Fatalf("identity wrong: %+v", svc)
	}
	if svc.Status != "待核验" || svc.WorkspaceID != ws.ID || svc.BundleID == "" {
		t.Fatalf("import metadata wrong: %+v", svc)
	}
	if svc.StartCmd != "systemctl start nginx" || svc.StopCmd != "systemctl stop nginx" || svc.StatusCmd != "systemctl status nginx --no-pager" {
		t.Fatalf("commands not inferred: %+v", svc)
	}
	for name, cmd := range map[string]string{"start": svc.StartCmd, "stop": svc.StopCmd, "restart": svc.RestartCmd, "status": svc.StatusCmd} {
		if err := core.ValidateServiceCommand(cmd); err != nil {
			t.Errorf("%s cmd unsafe: %v", name, err)
		}
	}
	if svc.ConfigPath != "/etc/nginx/nginx.conf" || svc.InstallPath != "/usr/local/nginx" || svc.LogPath != "/var/log/nginx/access.log" {
		t.Fatalf("paths not inferred: %+v", svc)
	}

	// 部署包同步生成，且含 import 标记、不含 inventory 凭据文件
	bundles, _ := c.ListBundles()
	if len(bundles) != 1 || !strings.Contains(bundles[0].Manifest, "import=workspace:1") {
		t.Fatalf("bundle not created: %+v", bundles)
	}
	bf := map[string]string{}
	_ = json.Unmarshal([]byte(bundles[0].FilesJSON), &bf)
	if _, ok := bf["inventory"]; ok {
		t.Fatal("inventory leaked into bundle")
	}

	// 重复导入更新而非新增（新产物能提取到命令时以新产物为准）
	if err := c.DB.Model(&model.Service{}).Where("id = ?", svc.ID).Update("start_cmd", "systemctl start nginx-custom").Error; err != nil {
		t.Fatal(err)
	}
	w = post(t, r, "/api/v1/services/import", map[string]any{"workspace_id": ws.ID}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("reimport=%d %s", w.Code, w.Body.String())
	}
	svcs, _ := c.ListServices()
	if len(svcs) != 1 || svcs[0].StartCmd != "systemctl start nginx" || svcs[0].Status != "待核验" {
		t.Fatalf("reimport should upsert in place: %+v", svcs)
	}

	// 从部署包重新提取仍可用
	w = post(t, r, "/api/v1/services/1/commands/rebuild", map[string]any{}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("rebuild=%d %s", w.Code, w.Body.String())
	}
	audit, _ := c.ListAudit()
	found := false
	for _, a := range audit {
		if a.Action == "service.import" {
			found = true
		}
	}
	if !found {
		t.Fatal("import not audited")
	}

	// 空产物（DRAFT 追问态）不得导入
	p2 := model.Plan{WorkspaceID: ws.ID, Stage: model.StageDraft, FilesJSON: "{}"}
	if err := c.DB.Create(&p2).Error; err != nil {
		t.Fatal(err)
	}
	if err := c.DB.Model(&ws).Update("latest_plan_id", p2.ID).Error; err != nil {
		t.Fatal(err)
	}
	w = post(t, r, "/api/v1/services/import", map[string]any{"workspace_id": ws.ID}, "engineer", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "产物为空") {
		t.Fatalf("empty plan guard: %d %s", w.Code, w.Body.String())
	}
}
