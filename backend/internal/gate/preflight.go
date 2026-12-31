package gate

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	reHandlerName = regexp.MustCompile(`(?m)^\s*-\s*name\s*:\s*["']?([^"'\n#]+)["']?`)
	reNotify      = regexp.MustCompile(`(?m)^\s*notify\s*:\s*(.+)$`)
	reUnsafeWhen  = regexp.MustCompile(`(?m)^\s*(when|that)\s*:\s*["'].*["']\s*(==|!=|>|<|in|not in)|^\s*-\s*["'].*["']\s*(==|!=|>|<|in|not in)`)
	reSrc         = regexp.MustCompile(`(?m)^\s*src\s*:\s*["']?([^"'\n#]+)["']?`)
	// 占位仓库地址 / 臆造的 repodata 要求：平台已自动注入真实仓库事实，产物不得再写占位或向用户索要
	rePlaceholderRepo = regexp.MustCompile(`(?i)(<\s*repo[-_]?(host|url|base)\s*>|example\.com|172\.28\.68\.1/opdeploy-repo|OPDEPLOY_REPO_URL|REPO_BASE_URL|your[-_]?repo|changeme|placeholder|repodata/repomd\.xml|createrepo)`)
)

// Preflight 对任意 AI 生成/自定义产物做静态一致性预检，
// 把「缺模板文件、handler 未定义、role 缺 tasks/main.yml、unsafe 条件、retries 无 until」
// 等在运行期必然报错的问题提前拦截，供 AI 自愈重试与门禁使用。
func Preflight(files map[string]string) []string {
	pb := files["playbook.yml"]
	if strings.TrimSpace(pb) == "" {
		return []string{"缺少 playbook.yml"}
	}
	var issues []string
	issues = append(issues, checkYAML(files)...)
	issues = append(issues, checkHandlers(pb, files)...)
	issues = append(issues, checkTemplateRefs(files)...)
	issues = append(issues, checkRoles(pb, files)...)
	issues = append(issues, checkParams(pb, files)...)
	issues = append(issues, checkRepoFacts(files)...)
	// 去重并保持顺序稳定
	seen := map[string]bool{}
	out := []string{}
	for _, x := range issues {
		if x != "" && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// checkYAML 用 YAML 解析器校验所有 .yml/.yaml 文件，避免缩进/引号/冒号错误留到执行期。
func checkYAML(files map[string]string) []string {
	var issues []string
	for name, content := range files {
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		dec := yaml.NewDecoder(strings.NewReader(content))
		for {
			var doc any
			err := dec.Decode(&doc)
			if err != nil {
				if err.Error() != "EOF" {
					issues = append(issues, fmt.Sprintf("%s YAML 解析失败: %s", name, strings.TrimSpace(err.Error())))
				}
				break
			}
		}
	}
	return issues
}

func checkHandlers(pb string, files map[string]string) []string {
	defined := map[string]bool{}
	for name, content := range files {
		if name != "playbook.yml" && !strings.HasSuffix(name, "/handlers/main.yml") && !strings.HasSuffix(name, "/handlers/main.yaml") {
			continue
		}
		for _, m := range reHandlerName.FindAllStringSubmatch(content, -1) {
			defined[strings.TrimSpace(m[1])] = true
		}
	}
	var issues []string
	for _, m := range reNotify.FindAllStringSubmatch(pb, -1) {
		for _, item := range parseNotifyList(m[1]) {
			if item != "" && !defined[item] {
				issues = append(issues, fmt.Sprintf("playbook.yml 中 notify 引用了未定义的 handler「%s」", item))
			}
		}
	}
	// 也检查 role 任务文件里的 notify
	for name, content := range files {
		if !strings.Contains(name, "/tasks/") {
			continue
		}
		for _, m := range reNotify.FindAllStringSubmatch(content, -1) {
			for _, item := range parseNotifyList(m[1]) {
				if item != "" && !defined[item] {
					issues = append(issues, fmt.Sprintf("%s 中 notify 引用了未定义的 handler「%s」", name, item))
				}
			}
		}
	}
	return issues
}

func parseNotifyList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		raw = strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		s := strings.Trim(strings.TrimSpace(part), `"'`)
		if s != "" && !strings.HasPrefix(s, "{{") {
			out = append(out, s)
		}
	}
	return out
}

func checkTemplateRefs(files map[string]string) []string {
	var issues []string
	for name, content := range files {
		if !strings.HasSuffix(name, "playbook.yml") && !strings.Contains(name, "/tasks/") {
			continue
		}
		role := ""
		if strings.HasPrefix(name, "roles/") {
			parts := strings.Split(name, "/")
			if len(parts) >= 2 {
				role = parts[1]
			}
		}
		for _, m := range reSrc.FindAllStringSubmatch(content, -1) {
			src := strings.TrimSpace(m[1])
			if src == "" || strings.Contains(src, "{{") || strings.Contains(src, "://") {
				continue
			}
			// 只校验看起来像文件路径的 src（Ansible template/copy 模块）
			if !strings.Contains(src, ".") && !strings.Contains(src, "/") {
				continue
			}
			candidates := []string{
				src,
				"templates/" + src,
				"files/" + src,
				path.Join(path.Dir(name), src),
			}
			if role != "" {
				candidates = append(candidates,
					"roles/"+role+"/templates/"+src,
					"roles/"+role+"/files/"+src,
					"roles/"+role+"/tasks/"+src,
				)
			}
			if !anyExist(files, candidates) {
				issues = append(issues, fmt.Sprintf("%s 引用的文件「%s」不在产物中", name, src))
			}
		}
	}
	return issues
}

func anyExist(files map[string]string, paths []string) bool {
	for _, p := range paths {
		p = path.Clean(p)
		if _, ok := files[p]; ok {
			return true
		}
	}
	return false
}

func checkRoles(pb string, files map[string]string) []string {
	var issues []string
	dec := yaml.NewDecoder(strings.NewReader(pb))
	for {
		var doc []map[string]any
		err := dec.Decode(&doc)
		if err != nil {
			break
		}
		for _, play := range doc {
			for _, key := range []string{"roles", "pre_tasks", "tasks", "post_tasks"} {
				v, ok := play[key]
				if !ok {
					continue
				}
				if key == "roles" {
					switch list := v.(type) {
					case []any:
						for _, item := range list {
							var roleName string
							switch r := item.(type) {
							case string:
								roleName = r
							case map[string]any:
								roleName, _ = r["role"].(string)
							}
							if roleName == "" || strings.HasPrefix(roleName, "{{") {
								continue
							}
							if !anyExist(files, []string{
								"roles/" + roleName + "/tasks/main.yml",
								"roles/" + roleName + "/tasks/main.yaml",
							}) {
								issues = append(issues, fmt.Sprintf("playbook.yml 引用 role「%s」，但缺少 roles/%s/tasks/main.yml", roleName, roleName))
							}
						}
					}
				}
			}
		}
	}
	return issues
}

// checkRepoFacts 拦截 AI 自拟占位仓库地址、向用户索要仓库地址、臆造 repodata 校验等幻觉。
func checkRepoFacts(files map[string]string) []string {
	var issues []string
	for name, content := range files {
		if strings.HasSuffix(name, ".md") {
			continue // 说明文档里的排查建议不算产物缺陷
		}
		for i, line := range strings.Split(content, "\n") {
			trim := strings.TrimSpace(line)
			if trim == "" || strings.HasPrefix(trim, "#") {
				continue
			}
			if rePlaceholderRepo.MatchString(trim) {
				issues = append(issues, fmt.Sprintf("%s:%d 含占位/臆造仓库信息（平台已自动注入真实仓库事实，禁止自拟仓库地址、索要 REPO_URL 或要求 repodata/createrepo）：%s",
					name, i+1, strings.TrimSpace(truncateLine(trim, 100))))
			}
		}
	}
	return issues
}

func checkParams(pb string, files map[string]string) []string {
	var issues []string
	if reUnsafeWhen.MatchString(pb) {
		issues = append(issues, "playbook.yml 含 unsafe when 条件（字符串字面量直接比较），Ansible 2.14 会判为 unsafe 并阻断")
	}
	for name, content := range files {
		if !strings.HasSuffix(name, "playbook.yml") && !strings.Contains(name, "/tasks/") {
			continue
		}
		if strings.Contains(content, "retries:") && !strings.Contains(content, "until:") {
			issues = append(issues, fmt.Sprintf("%s 声明了 retries 但缺少 until，Ansible 会报错", name))
		}
		if strings.Contains(content, "failed_when: false") && strings.Contains(content, "retries:") {
			issues = append(issues, fmt.Sprintf("%s 同时使用 failed_when: false 与 retries，会吞掉失败", name))
		}
	}
	return issues
}
