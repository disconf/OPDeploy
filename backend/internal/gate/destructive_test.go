package gate

import (
	"strings"
	"testing"
)

const cleanupPlaybook = `---
- name: 部署 demo
  hosts: target
  tasks:
    - name: 卸载已有服务
      yum:
        name: nginx
        state: absent
    - name: 杀掉旧进程
      shell: pkill -9 nginx
    - name: 删除旧目录
      file:
        path: /usr/local/nginx
        state: absent
    - name: 存活性检查
      uri:
        url: "http://127.0.0.1:8080/health"
      register: probe
      retries: 3
      until: probe.status == 200
  handlers:
    - name: reload demo
      systemd:
        name: demo
        state: reloaded
`

func TestDestructiveOpsBlockedByDefaultAndAllowedOnConfirm(t *testing.T) {
	files := map[string]string{"playbook.yml": cleanupPlaybook}
	ops := DestructiveOps(files)
	if len(ops) < 3 {
		t.Fatalf("expected destructive ops detected, got %v", ops)
	}
	g := Run(files, false)
	c := findCheck(g, "G7")
	if c == nil || c.Pass {
		t.Fatalf("G7 should fail by default: %+v", c)
	}
	if !strings.Contains(c.Detail, "允许清理已有服务") {
		t.Fatalf("G7 detail missing confirmation hint: %s", c.Detail)
	}
	g2 := Run(files, false, Options{AllowCleanup: true})
	if c2 := findCheck(g2, "G7"); c2 == nil || !c2.Pass {
		t.Fatalf("G7 should pass with explicit confirmation: %+v", c2)
	}
	// 正常部署启停（stop/restart/reload）不应被误判为清理
	normal := map[string]string{"commands.sh": "systemctl stop nginx\nsystemctl restart nginx\nsystemctl reload nginx\n"}
	if got := DestructiveOps(normal); len(got) != 0 {
		t.Fatalf("normal service stop/restart must not be flagged: %v", got)
	}
}

func TestPlaceholderRepoRejectedByPreflight(t *testing.T) {
	files := map[string]string{
		"playbook.yml": `---
- hosts: target
  tasks:
    - name: 下载制品
      get_url:
        url: "http://172.28.68.1/opdeploy-repo/pkg/nginx.tar.gz"
        dest: /tmp/nginx.tar.gz
`,
	}
	issues := Preflight(files)
	found := false
	for _, x := range issues {
		if strings.Contains(x, "占位/臆造仓库信息") {
			found = true
		}
	}
	if !found {
		t.Fatalf("placeholder repo URL should be rejected, got %v", issues)
	}
}

func findCheck(r Result, id string) *Check {
	for i := range r.Checks {
		if r.Checks[i].ID == id {
			return &r.Checks[i]
		}
	}
	return nil
}
