package probe

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestParseOutputJSONCallbackAndText(t *testing.T) {
	env := `{"ip":"172.28.68.54","os_family":"RedHat","os":"CentOS Linux 7 (Core)","os_version":"7.9.2009","arch":"x86_64","python_version":"Python 2.7.5","pkg_mgr":"yum","service_mgr":"systemd","selinux":"Enforcing","firewall":"active","ipv4":["172.28.68.54"],"default_ip":"172.28.68.54","installed_raw":"1.25.3|binary","yum_repos":["base","nginx-org"],"ipv4_only":false,"repo_raw":"failure: repodata/repomd.xml from nginx-org: [Errno 14] curl#7 - \"Failed connect to nginx.org:80; Connection timed out\"\nEXIT:1","platform_repo_ok":true,"outbound_ok":false,"listening_ports":["80/tcp"],"disk_free":"20G","mem_total":"3789MB"}`
	jsonOut := `{"plays":[{"tasks":[{"task":{"name":"输出环境事实"},"hosts":{"172.28.68.54":{"msg":"OPDEPLOY_PROBE_JSON:` + env + `"}}}]}]}`
	textOut := "ok: [172.28.68.54] => {\n  \"msg\": \"OPDEPLOY_PROBE_JSON:" + env + "\"\n}\n"

	for name, raw := range map[string]string{"json_callback": jsonOut, "text_callback": textOut} {
		t.Run(name, func(t *testing.T) {
			got := parseOutput(raw)
			r, ok := got["172.28.68.54"]
			if !ok || !r.Reachable {
				t.Fatalf("expected reachable host, got %+v", got)
			}
			h := r.HostEnv
			normalize(&h, "nginx", "http://172.28.68.53:8081", r.InstalledRaw, r.RepoRaw)
			if h.Arch != "x86_64" || h.PkgMgr != "yum" {
				t.Fatalf("unexpected facts: %+v", h)
			}
			if h.RepoOK || !strings.Contains(h.RepoError, "timed out") {
				t.Fatalf("expected repo failure detected: %+v", h)
			}
			if len(h.ServiceInstalled) != 1 || h.ServiceInstalled[0].Managed != "binary" {
				t.Fatalf("expected binary conflict: %+v", h.ServiceInstalled)
			}
			text := (&EnvSnapshot{Hosts: []HostEnv{h}}).PromptText()
			for _, want := range []string{"172.28.68.54", "yum", "系统软件源不可达", "非包管理器安装", "实际 IPv4"} {
				if !strings.Contains(text, want) {
					t.Fatalf("prompt missing %q:\n%s", want, text)
				}
			}
		})
	}
}

// 线上控制端 ansible-core 无 json stdout callback，文本 callback 会把
// debug.msg 里的 marker JSON 转义成字符串字面量，曾导致事实解析全空、
// 布尔零值被当成「无公网出口/仓库不可达」、成功探测被误判 unreachable。
func TestParseOutputRealTextCallbackEscapedMarker(t *testing.T) {
	raw := `PLAY [探测目标机环境] *****************************************************

TASK [输出环境事实] ***********************************************************
ok: [172.28.68.54] => {
    "msg": "OPDEPLOY_PROBE_JSON:{\"ip\": \"172.28.68.54\", \"os_family\": \"RedHat\", \"arch\": \"x86_64\", \"pkg_mgr\": \"yum\", \"ipv4\": [\"172.28.68.54\"], \"platform_repo_ok\": true, \"outbound_ok\": false, \"disk_free\": \"20G\", \"mem_total\": \"3789MB\"}"
}

PLAY RECAP *********************************************************************
172.28.68.54 : ok=20 changed=0 unreachable=0 failed=0 skipped=0 rescued=0 ignored=0
`
	got := parseOutput(raw)
	r, ok := got["172.28.68.54"]
	if !ok || !r.Reachable || !r.FactsParsed {
		t.Fatalf("escaped marker should be parsed: %+v", got)
	}
	if r.Arch != "x86_64" || r.PkgMgr != "yum" || !r.PlatformRepoOK || r.OutboundOK {
		t.Fatalf("facts lost: %+v", r.HostEnv)
	}
	h := r.HostEnv
	normalize(&h, "nginx", "http://172.28.68.53:8081", r.InstalledRaw, r.RepoRaw)
	for _, w := range h.Warnings {
		if strings.Contains(w, "无法访问平台软件仓库") {
			t.Fatalf("false alarm on reachable repo: %+v", h.Warnings)
		}
	}
	if !containsWarning(h.Warnings, "无公网出口") {
		t.Fatalf("real outbound=false should be reported: %+v", h.Warnings)
	}
}

func TestRecapSuccessWithoutMarkerDoesNotProduceFalseWarnings(t *testing.T) {
	raw := `PLAY [探测目标机环境] *****************************************************
TASK [输出环境事实] ***********************************************************
ok: [172.28.68.54] => {}
PLAY RECAP *********************************************************************
172.28.68.54 : ok=20 changed=0 unreachable=0 failed=0 skipped=0 rescued=0 ignored=0
`
	if !recapSuccess(raw, "172.28.68.54") {
		t.Fatal("successful recap should be recognized")
	}
	if recapSuccess(raw+"\nfatal: [172.28.68.54]: UNREACHABLE! => {}", "172.28.68.54") {
		t.Fatal("unreachable output must not be treated as success")
	}
	h := HostEnv{IP: "172.28.68.54", Reachable: true, FactsParsed: false}
	normalize(&h, "nginx", "http://172.28.68.53:8081", "", "")
	for _, w := range h.Warnings {
		if strings.Contains(w, "无公网出口") || strings.Contains(w, "无法访问平台软件仓库") {
			t.Fatalf("unparsed facts must not produce network claims: %+v", h.Warnings)
		}
	}
	if !containsWarning(h.Warnings, "环境事实未解析") {
		t.Fatalf("should explicitly warn about unparsed facts: %+v", h.Warnings)
	}
	text := (&EnvSnapshot{Hosts: []HostEnv{h}}).PromptText()
	if strings.Contains(text, "公网出口=false") || strings.Contains(text, "平台仓库可达=false") {
		t.Fatalf("prompt must not feed zero values to AI:\n%s", text)
	}
	if !strings.Contains(text, "环境事实未解析") {
		t.Fatalf("prompt should state facts unparsed:\n%s", text)
	}
}

func containsWarning(ws []string, kw string) bool {
	for _, w := range ws {
		if strings.Contains(w, kw) {
			return true
		}
	}
	return false
}

func TestPromptTextNilSafe(t *testing.T) {
	var s *EnvSnapshot
	if s.PromptText() != "" {
		t.Fatal("nil snapshot should produce empty prompt")
	}
}

func TestBuildPlaybookYAMLAndFactTypes(t *testing.T) {
	pb := buildPlaybook("nginx", "http://172.28.68.53:8081")
	var doc []struct {
		Tasks []map[string]any `yaml:"tasks"`
	}
	if err := yaml.Unmarshal([]byte(pb), &doc); err != nil {
		lines := strings.Split(pb, "\n")
		for i := 145; i < len(lines) && i < 160; i++ {
			t.Logf("%d: %s", i+1, lines[i])
		}
		t.Fatalf("probe playbook is not valid YAML: %v", err)
	}
	if len(doc) != 1 || len(doc[0].Tasks) < 15 {
		t.Fatalf("unexpected probe tasks: %+v", doc)
	}
	// 列表/布尔事实使用 to_json | from_json 保证 Jinja 原生类型，且外层必须有 YAML 引号
	for _, want := range []string{
		"ipv4: \"{{", "yum_repos: \"{{", "listening_ports: \"{{",
		"ipv4_only: \"{{", "platform_repo_ok: \"{{", "outbound_ok: \"{{",
		"to_json | from_json",
		"installed_raw: \"{{ (p_installed.stdout_lines",
		"repo_raw: \"{{ (p_repo_state.stdout_lines",
	} {
		if !strings.Contains(pb, want) {
			t.Fatalf("probe playbook missing %q", want)
		}
	}
	// 模拟 Jinja 渲染后仍须是合法 YAML（验证无裸换行破坏引号字符串）
	rendered := regexp.MustCompile(`\{\{[^}]*\}\}`).ReplaceAllString(pb, "value")
	var check []struct {
		Tasks []map[string]any `yaml:"tasks"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &check); err != nil {
		t.Fatalf("rendered probe playbook YAML invalid: %v", err)
	}
}
