package core

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// serviceCommands 从部署产物提取的 CMDB 启停档案。
type serviceCommands struct {
	StartCmd    string
	StopCmd     string
	RestartCmd  string
	StatusCmd   string
	ConfigFiles string
	ConfigPath  string
	LogPath     string
	InstallPath string
}

var (
	reCaseLabel = regexp.MustCompile(`(?m)^\s*([a-zA-Z0-9_*|]+)\)\s*$`)
	reVarAssign = regexp.MustCompile(`^([A-Z_][A-Z0-9_]*)=(.*)$`)
	reVarRef    = regexp.MustCompile(`\$\{?([A-Z_][A-Z0-9_]*)\}?`)
	reActionVerb = regexp.MustCompile(`(?i)\b(start|stop|restart|reload|status)\b`)
	rePath      = regexp.MustCompile(`/[^\s、,，;；)）"']+`)
	reLabelParen = regexp.MustCompile(`[（(][^）)]*[）)]`)
)

// inferServiceCommands 解析 AI 生成的 commands.sh（case 形式）与 ports-and-paths.md，
// 提取可直接执行的启停命令与配置路径；解析不到时用 systemd/service 兜底，绝不臆造复杂 shell。
func inferServiceCommands(files map[string]string, svcName string) serviceCommands {
	out := serviceCommands{}
	vars := map[string]string{}
	script := files["commands.sh"]

	// 先收集变量赋值，做多轮展开以支持 CONF="${PREFIX}/conf/nginx.conf"
	for _, line := range strings.Split(script, "\n") {
		m := reVarAssign.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		v := strings.Trim(strings.TrimSpace(m[2]), `"'`)
		if strings.Contains(v, "$(") || strings.Contains(v, "`") {
			continue
		}
		vars[m[1]] = v
	}
	for i := 0; i < 3; i++ {
		for k, v := range vars {
			vars[k] = expandVars(v, vars)
		}
	}

	// case 段：段名 -> 段内最后一条可执行命令
	sections := map[string][]string{}
	lines := strings.Split(script, "\n")
	current := ""
	inCase := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "case ") {
			inCase = true
			continue
		}
		if !inCase {
			continue
		}
		if line == "esac" {
			break
		}
		if m := reCaseLabel.FindStringSubmatch(line); m != nil {
			current = m[1]
			continue
		}
		if current == "" || line == ";;" {
			continue
		}
		cmd := normalizeShellLine(line, vars)
		if cmd != "" {
			sections[current] = append(sections[current], cmd)
		}
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if cmds := sections[k]; len(cmds) > 0 {
				return cmds[len(cmds)-1]
			}
		}
		return ""
	}
	out.StartCmd = pick("start")
	out.RestartCmd = pick("restart", "reload")
	out.StatusCmd = pick("status")
	out.StopCmd = pick("stop")

	// 兼容「系统侧直连命令」这类裸命令清单（内置 nginx 模板即此格式）
	bare := bareCommands(script, vars)
	if out.StartCmd == "" {
		out.StartCmd = bare["start"]
	}
	if out.StopCmd == "" {
		out.StopCmd = bare["stop"]
	}
	if out.RestartCmd == "" {
		out.RestartCmd = bare["restart"]
	}
	if out.StatusCmd == "" {
		out.StatusCmd = bare["status"]
	}

	// 兜底：真实产物常缺 stop 段，按 start/status 的服务单元名推导
	if out.StopCmd == "" {
		out.StopCmd = deriveStop(out.StartCmd, out.StatusCmd, svcName)
	}
	if out.StartCmd == "" {
		out.StartCmd = systemdCmd("start", svcName)
	}
	if out.StopCmd == "" {
		out.StopCmd = systemdCmd("stop", svcName)
	}
	if out.RestartCmd == "" {
		out.RestartCmd = systemdCmd("restart", svcName)
	}
	if out.StatusCmd == "" {
		out.StatusCmd = systemdCmd("status", svcName)
	}
	// 只保留可安全下发的命令
	out.StartCmd = safeCmd(out.StartCmd)
	out.StopCmd = safeCmd(out.StopCmd)
	out.RestartCmd = safeCmd(out.RestartCmd)
	out.StatusCmd = safeCmd(out.StatusCmd)

	// 路径事实来自 ports-and-paths.md 的中式标签行
	paths := parsePathFacts(files["ports-and-paths.md"])
	out.ConfigPath = paths["主配置"]
	out.LogPath = paths["日志"]
	out.InstallPath = paths["安装前缀"]
	if out.ConfigPath == "" {
		out.ConfigPath = paths["配置路径"]
	}
	var cf []string
	for _, k := range []string{"主配置", "配置备份", "systemd 单元", "站点根目录"} {
		if v := paths[k]; v != "" && !containsStr(cf, v) {
			cf = append(cf, v)
		}
	}
	out.ConfigFiles = strings.Join(cf, ",")
	return out
}

// bareCommands 收集脚本里可直接执行的服务管理裸命令（非 case 分支）。
func bareCommands(script string, vars map[string]string) map[string]string {
	out := map[string]string{}
	for _, raw := range strings.Split(script, "\n") {
		cmd := normalizeShellLine(raw, vars)
		if cmd == "" || ValidateServiceCommand(cmd) != nil {
			continue
		}
		verb := strings.ToLower(reActionVerb.FindString(cmd))
		if verb == "" {
			continue
		}
		if _, exists := out[verb]; !exists {
			out[verb] = cmd
		}
	}
	return out
}

func normalizeShellLine(line string, vars map[string]string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") || line == ";;" || line == "esac" {
		return ""
	}
	low := strings.ToLower(line)
	for _, p := range []string{"set -", "echo ", "exit ", "printf ", "read ", "export ", "local ", "usage:"} {
		if strings.HasPrefix(low, p) {
			return ""
		}
	}
	if reVarAssign.MatchString(line) || strings.HasPrefix(line, "if ") || strings.HasPrefix(line, "fi") {
		return ""
	}
	// "cmd1 && cmd2" 取最后一段，避免把配置校验带进启停命令
	parts := strings.Split(line, "&&")
	cmd := strings.TrimSpace(parts[len(parts)-1])
	cmd = strings.Trim(cmd, `"'`)
	cmd = expandVars(cmd, vars)
	// 去掉包装引号后的 ${BIN} 形式
	cmd = strings.ReplaceAll(cmd, `"`, "")
	return strings.TrimSpace(cmd)
}

func expandVars(s string, vars map[string]string) string {
	return reVarRef.ReplaceAllStringFunc(s, func(m string) string {
		key := strings.Trim(strings.TrimPrefix(m, "$"), "{}")
		if v, ok := vars[key]; ok {
			return v
		}
		return ""
	})
}

func deriveStop(start, status, svcName string) string {
	base := start
	if base == "" {
		base = status
	}
	for _, verb := range []string{"start", "status", "restart", "reload"} {
		if strings.Contains(base, " "+verb+" ") || strings.HasSuffix(base, " "+verb) {
			return strings.Replace(base, verb, "stop", 1)
		}
	}
	return systemdCmd("stop", svcName)
}

func systemdCmd(verb, name string) string {
	if name == "" {
		return ""
	}
	return "systemctl " + verb + " " + name
}

func safeCmd(cmd string) string {
	if ValidateServiceCommand(cmd) != nil {
		return ""
	}
	return cmd
}

// ValidateServiceCommand 只允许单条服务管理命令，禁止 shell 元字符与危险操作。
// 命令经 Ansible command 模块执行（不经过 shell），杜绝拼接注入。
func ValidateServiceCommand(cmd string) error {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return errors.New("命令为空")
	}
	if len(cmd) > 255 {
		return errors.New("命令超过 255 字符")
	}
	if strings.ContainsAny(cmd, ";&|`$<>\n\r\\") {
		return fmt.Errorf("命令含禁止的 shell 元字符: %s", cmd)
	}
	low := strings.ToLower(cmd)
	for _, bad := range []string{"rm -", "mkfs", "dd if", "reboot", "shutdown", "poweroff", "killall", "kill -", "pkill", ":(){", "curl ", "wget "} {
		if strings.Contains(low, bad) {
			return fmt.Errorf("命令含危险操作 %q: %s", bad, cmd)
		}
	}
	if !reActionVerb.MatchString(cmd) {
		return fmt.Errorf("命令不含服务管理动作(start/stop/restart/reload/status): %s", cmd)
	}
	return nil
}

func parsePathFacts(doc string) map[string]string {
	out := map[string]string{}
	for _, raw := range strings.Split(doc, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(line, "- "))
		idx := strings.IndexAny(body, "：:")
		if idx < 0 {
			continue
		}
		label := normalizePathLabel(body[:idx])
		value := strings.TrimSpace(body[idx+1:])
		m := rePath.FindString(value)
		if m == "" || strings.Contains(m, "{{") {
			continue
		}
		out[label] = strings.TrimRight(m, "。）)")
	}
	return out
}

// normalizePathLabel 去掉「安装前缀（prefix）」这类括号补充，并把「日志与 pid」归到「日志」，
// 让中式标签行的路径事实能稳定命中 CMDB 档案字段。
func normalizePathLabel(s string) string {
	s = strings.TrimSpace(reLabelParen.ReplaceAllString(s, ""))
	if strings.HasPrefix(s, "日志") {
		return "日志"
	}
	return s
}

func pickNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
