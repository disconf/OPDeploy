package gate

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// reDestructive 命中的都是「会卸载/停掉/删除目标机上已有服务或数据」的动作，
// 默认一律禁止；只有用户显式勾选允许清理时才放行。
var reDestructive = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"包管理器卸载", regexp.MustCompile(`(?i)\b(yum|dnf|apt-get|apt|zypper)\b[^|\n;&]*\b(remove|erase|autoremove|purge)\b`)},
	{"rpm/dpkg 卸载", regexp.MustCompile(`(?i)\brpm\s+(-e|--erase|-evh|--nodeps)|\b dpkg\s+(-r|--remove|-P|--purge)\b`)},
	{"杀进程", regexp.MustCompile(`(?i)\b(pkill|killall)\b|\bkill\s+-9\b`)},
	// 仅拦「禁用/遮蔽」已有服务；systemctl stop/restart/reload 属正常部署与运维启停，不视为清理
	{"禁用/遮蔽已有服务", regexp.MustCompile(`(?i)\bsystemctl\s+(disable|mask)\b`)},
	{"删除已有目录/文件", regexp.MustCompile(`(?i)\brm\s+-[rRfF]{1,2}\b`)},
	{"包模块卸载", regexp.MustCompile(`(?i)^\s*(?:-\s*)?(?:name\s*:\s*.*\n\s*)?(yum|dnf|apt|package)\s*:\s*$`)},
}

// 精确匹配模块块内的 state: absent，避免误伤普通安装任务与普通单行正则的跨行漏判。
var (
	rePackageStateAbsent = regexp.MustCompile(`(?is)(\byum\s*:|\bdnf\s*:|\bapt\s*:|\bpackage\s*:)(\s+[^\n]*\n){0,8}?\s*state\s*:\s*absent\b`)
	reFileStateAbsent    = regexp.MustCompile(`(?is)\bfile\s*:(\s+[^\n]*\n){0,8}?\s*state\s*:\s*absent\b`)
)

// DestructiveOps 返回产物中未经授权的破坏性操作描述（已排序去重）。
func DestructiveOps(files map[string]string) []string {
	var out []string
	for name, content := range files {
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".yml") && !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".sh") && !strings.HasSuffix(lower, ".j2") {
			continue
		}
		if strings.HasSuffix(lower, ".md") {
			continue
		}
		if rePackageStateAbsent.MatchString(content) {
			out = append(out, fmt.Sprintf("%s: 包管理模块含 state: absent（卸载已有软件包）", name))
		}
		if reFileStateAbsent.MatchString(content) {
			out = append(out, fmt.Sprintf("%s: file 模块含 state: absent（删除已有目录/文件）", name))
		}
		for i, line := range strings.Split(content, "\n") {
			trim := strings.TrimSpace(line)
			if trim == "" || strings.HasPrefix(trim, "#") {
				continue
			}
			for _, r := range reDestructive {
				if r.kind == "包模块卸载" {
					continue // 由 rePackageStateAbsent 精确判定
				}
				if r.re.MatchString(trim) {
					out = append(out, fmt.Sprintf("%s:%d %s → %s", name, i+1, r.kind, truncateLine(trim, 120)))
					break
				}
			}
		}
	}
	sort.Strings(out)
	return dedup(out)
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func truncateLine(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
