package gate

import (
	"strings"
	"testing"
)

func TestPreflightCatchesCommonAIFailures(t *testing.T) {
	files := map[string]string{
		"playbook.yml": `---
- name: demo
  hosts: target
  tasks:
    - name: 复制配置
      template:
        src: app.conf.j2
        dest: /etc/app/app.conf
      notify: reload app
    - name: 存活性检查
      uri:
        url: http://127.0.0.1:8080/health
      retries: 5
      delay: 2
    - name: unsafe 比较
      assert:
        that: "'x86_64' == 'x86_64'"
  roles:
    - myapp
  handlers:
    - name: restart app
      service:
        name: app
        state: restarted
`,
	}
	issues := Preflight(files)
	joined := strings.Join(issues, "\n")
	for _, want := range []string{"notify", "reload app", "app.conf.j2", "roles/myapp/tasks/main.yml", "unsafe", "until"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("preflight missed %q:\n%s", want, joined)
		}
	}
}

func TestPreflightPassValidArtifact(t *testing.T) {
	files := map[string]string{
		"playbook.yml": `---
- name: demo
  hosts: target
  tasks:
    - name: 下发配置
      template:
        src: roles/myapp/templates/app.conf.j2
        dest: /etc/app/app.conf
      notify: reload app
    - name: 存活性检查
      uri:
        url: http://127.0.0.1:8080/health
        status_code: 200
      register: probe
      retries: 5
      delay: 2
      until: probe.status == 200
  handlers:
    - name: reload app
      systemd:
        name: app
        state: reloaded
`,
		"roles/myapp/templates/app.conf.j2": "port=8080\n",
	}
	if issues := Preflight(files); len(issues) > 0 {
		t.Fatalf("unexpected preflight issues: %v", issues)
	}
}
