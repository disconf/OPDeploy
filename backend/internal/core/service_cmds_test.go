package core

import (
	"strings"
	"testing"
)

const realCommandsSH = ` #!/usr/bin/env bash
# nginx 1.30.0（平台仓库源码包编译部署，目标机 172.28.68.54）
set -euo pipefail

PREFIX=/usr/local/nginx
CONF="${PREFIX}/conf/nginx.conf"
BIN="${PREFIX}/sbin/nginx"

case "${1:-status}" in
  configtest)
    "${BIN}" -t -c "${CONF}"
    ;;
  start)
    systemctl start nginx
    ;;
  reload)
    "${BIN}" -t -c "${CONF}" && systemctl reload nginx
    ;;
  restart)
    "${BIN}" -t -c "${CONF}" && systemctl restart nginx
    ;;
  status)
    systemctl status nginx --no-pager
    ;;
  logs)
    echo "${PREFIX}/logs/access.log"
    ;;
  *)
    echo "用法: $0 {configtest|start|reload|restart|status|logs}"
    exit 2
    ;;
esac
`

const realPathsMD = ` # nginx 1.30.0（源码编译）端口与路径说明

## 安装与构建路径
- 安装前缀：/usr/local/nginx
- 可执行文件：/usr/local/nginx/sbin/nginx
- 主配置：/usr/local/nginx/conf/nginx.conf
- 配置备份：/usr/local/nginx/conf/nginx.conf.opdeploy.bak
- 日志：/usr/local/nginx/logs/access.log、/usr/local/nginx/logs/error.log
- systemd 单元：/etc/systemd/system/nginx.service
`

func TestInferServiceCommandsFromRealArtifact(t *testing.T) {
	got := inferServiceCommands(map[string]string{
		"commands.sh":        realCommandsSH,
		"ports-and-paths.md": realPathsMD,
	}, "nginx")
	want := map[string]string{
		"start":   "systemctl start nginx",
		"stop":    "systemctl stop nginx",
		"restart": "systemctl restart nginx",
		"status":  "systemctl status nginx --no-pager",
	}
	for k, w := range want {
		var v string
		switch k {
		case "start":
			v = got.StartCmd
		case "stop":
			v = got.StopCmd
		case "restart":
			v = got.RestartCmd
		case "status":
			v = got.StatusCmd
		}
		if v != w {
			t.Errorf("%s = %q, want %q", k, v, w)
		}
	}
	if got.ConfigPath != "/usr/local/nginx/conf/nginx.conf" {
		t.Errorf("config path = %q", got.ConfigPath)
	}
	if got.InstallPath != "/usr/local/nginx" {
		t.Errorf("install path = %q", got.InstallPath)
	}
	for _, p := range []string{"/usr/local/nginx/conf/nginx.conf", "/etc/systemd/system/nginx.service"} {
		if !strings.Contains(got.ConfigFiles, p) {
			t.Errorf("config files missing %s: %s", p, got.ConfigFiles)
		}
	}
	for _, c := range []string{got.StartCmd, got.StopCmd, got.RestartCmd, got.StatusCmd} {
		if err := ValidateServiceCommand(c); err != nil {
			t.Errorf("extracted cmd rejected: %v (%s)", err, c)
		}
	}
}

// 真实 AI 产物的标签常带括号补充或「日志与 pid」这类变体，路径事实必须仍能提取。
func TestParsePathFactsParenthesizedLabels(t *testing.T) {
	doc := `# nginx 1.30.0（源码部署）端口与路径说明
- 监听地址：172.28.68.54:8080（仅绑定本机网卡 IPv4）
- 站点根目录：/usr/local/nginx/html
- 安装前缀（prefix）：/usr/local/nginx
- 主配置：/usr/local/nginx/conf/nginx.conf
- 配置备份（回滚点）：/usr/local/nginx/conf/backup/nginx.conf.opdeploy.bak
- 日志与 pid：/usr/local/nginx/logs/access.log、error.log、nginx.pid
- systemd 单元：/etc/systemd/system/nginx.service
`
	got := parsePathFacts(doc)
	for k, want := range map[string]string{
		"安装前缀":   "/usr/local/nginx",
		"主配置":    "/usr/local/nginx/conf/nginx.conf",
		"配置备份":   "/usr/local/nginx/conf/backup/nginx.conf.opdeploy.bak",
		"日志":     "/usr/local/nginx/logs/access.log",
		"systemd 单元": "/etc/systemd/system/nginx.service",
		"站点根目录":  "/usr/local/nginx/html",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if got["监听地址"] != "" {
		t.Errorf("non-path label should not produce a path: %q", got["监听地址"])
	}
	cmds := inferServiceCommands(map[string]string{"ports-and-paths.md": doc}, "nginx")
	if cmds.InstallPath != "/usr/local/nginx" || cmds.LogPath != "/usr/local/nginx/logs/access.log" {
		t.Errorf("cmdb paths not inferred: %+v", cmds)
	}
	if !strings.Contains(cmds.ConfigFiles, "/etc/systemd/system/nginx.service") {
		t.Errorf("config files wrong: %s", cmds.ConfigFiles)
	}
}

func TestJoinPortsSkipsInvalid(t *testing.T) {
	if got := joinPorts([]int{0, 8080, -1, 70000}); got != "8080" {
		t.Errorf("joinPorts = %q", got)
	}
	if got := joinPorts([]int{0}); got != "" {
		t.Errorf("joinPorts(0) = %q, want empty", got)
	}
}

func TestInferServiceCommandsFallback(t *testing.T) {
	got := inferServiceCommands(map[string]string{}, "redis")
	if got.StartCmd != "systemctl start redis" || got.StopCmd != "systemctl stop redis" {
		t.Fatalf("fallback broken: %+v", got)
	}
}

func TestValidateServiceCommandRejectsInjection(t *testing.T) {
	for _, bad := range []string{
		"systemctl start nginx; rm -rf /",
		"systemctl start nginx && curl http://x",
		"$(whoami)",
		"systemctl start nginx | tee /tmp/a",
		"bash -c 'rm -rf /'",
		"echo hi",
		"",
	} {
		if err := ValidateServiceCommand(bad); err == nil {
			t.Errorf("should reject %q", bad)
		}
	}
	for _, ok := range []string{
		"systemctl start nginx",
		"systemctl status nginx --no-pager",
		"/usr/local/nginx/sbin/nginx -s stop",
		"service nginx restart",
	} {
		if err := ValidateServiceCommand(ok); err != nil {
			t.Errorf("should allow %q: %v", ok, err)
		}
	}
}

const builtinCommandsSH = `#!/usr/bin/env bash
set -euo pipefail
INVENTORY="${INVENTORY:-./inventory}"
start()   { ansible-playbook -i "$INVENTORY" playbook.yml --tags start; }
stop()    { ansible-playbook -i "$INVENTORY" playbook.yml --tags stop; }

# 系统侧直连命令（仅授权主机）
systemctl start nginx
systemctl stop nginx
systemctl reload nginx
nginx -t

case "${1:-check}" in
  start|stop|reload|check|logs) "$1" ;;
  *) echo "usage" >&2; exit 2 ;;
esac
`

func TestInferServiceCommandsFromBuiltinTemplate(t *testing.T) {
	got := inferServiceCommands(map[string]string{"commands.sh": builtinCommandsSH}, "nginx")
	if got.StartCmd != "systemctl start nginx" || got.StopCmd != "systemctl stop nginx" {
		t.Fatalf("bare commands not extracted: %+v", got)
	}
	if got.RestartCmd != "systemctl restart nginx" {
		t.Errorf("restart fallback = %q", got.RestartCmd)
	}
	if got.StatusCmd != "systemctl status nginx" {
		t.Errorf("status fallback = %q", got.StatusCmd)
	}
}
