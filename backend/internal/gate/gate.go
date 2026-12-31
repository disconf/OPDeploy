package gate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"opdeploy/internal/template"
)

// Check 6 项静态门禁（FR-04）。任一不过，禁止执行。
type Check struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail"`
}

type Result struct {
	Checks   []Check  `json:"checks"`
	Warnings []string `json:"warnings"`
	PassAll  bool     `json:"pass_all"`
}

// Options 门禁可选参数；AllowCleanup 只在用户显式确认后才为 true。
type Options struct {
	AllowCleanup bool
}

var reLatest = regexp.MustCompile(`(?i)(:\s*latest\b|version\s*[:=]\s*["']?latest\b|tag\s*[:=]\s*["']?latest\b)`)

// Run 对任意自定义/AI 生成的产物执行通用门禁，不绑定具体服务。
// opt 为可变参数，保持既有调用点兼容；默认不允许任何破坏性清理操作。
func Run(files map[string]string, dryRun bool, opt ...Options) Result {
	o := Options{}
	if len(opt) > 0 {
		o = opt[0]
	}
	all := ""
	for _, v := range files {
		all += "\n" + v
	}
	pb := files["playbook.yml"]
	r := Result{}
	add := func(id, name string, pass bool, detail string) {
		r.Checks = append(r.Checks, Check{ID: id, Name: name, Pass: pass, Detail: detail})
	}

	latestOK := !reLatest.MatchString(all)
	add("G1", "禁用 latest 版本", latestOK,
		truth(latestOK, "所有版本已锁定", "检测到 latest 浮动版本"))

	noBind := !strings.Contains(all, "0.0.0.0")
	add("G2", "禁止 0.0.0.0 裸露监听", noBind,
		truth(noBind, "未发现公网裸绑", "检测到 0.0.0.0，须改为 127.0.0.1 或内网地址"))

	archOK := (strings.Contains(pb, "uname -m") || strings.Contains(pb, "ansible_architecture")) &&
		strings.Contains(pb, "assert")
	add("G3", "目标架构断言", archOK,
		truth(archOK, "含架构采集与 assert 断言", "缺少架构断言，禁止跨架构部署"))

	probeOK := strings.Contains(pb, "retries:") &&
		(strings.Contains(pb, "uri:") || strings.Contains(pb, "wait_for:") || strings.Contains(pb, "command:") || strings.Contains(pb, "shell:")) &&
		(strings.Contains(pb, "handlers:") || strings.Contains(pb, "rollback") || strings.Contains(pb, "回滚"))
	add("G4", "健康探针与回滚点", probeOK,
		truth(probeOK, "含存活性探针、重试与 handler/回滚机制", "缺少存活性探针或回滚机制"))

	secretOK := !template.HasSecret(all)
	add("G5", "无明文凭据", secretOK,
		truth(secretOK, "未发现明文口令/私钥/Token", "检测到疑似明文凭据，须改用 Vault 引用"))

	if err := template.ValidateFiles(files); err != nil {
		r.Warnings = append(r.Warnings, "产物合法性告警: "+err.Error())
	}

	synOK, synMsg := SyntaxDryRun(files, dryRun)
	if synOK {
		if issues := Preflight(files); len(issues) > 0 {
			synOK = false
			synMsg = "产物一致性预检未通过：" + strings.Join(issues, "；")
		} else {
			synMsg += "；产物引用/处理器一致性预检通过（未连目标机，避免误改）"
		}
	}
	add("G6", "ansible 语法检查与产物一致性预检", synOK, synMsg)

	ops := DestructiveOps(files)
	cleanupOK := len(ops) == 0 || o.AllowCleanup
	cleanupDetail := "未发现卸载/停服/杀进程/删除已有服务数据的任务"
	switch {
	case len(ops) > 0 && o.AllowCleanup:
		cleanupDetail = "用户已显式允许清理，放行 " + fmt.Sprintf("%d", len(ops)) + " 处破坏性操作（须含备份与冲突检查）"
	case len(ops) > 0:
		cleanupDetail = "检测到 " + fmt.Sprintf("%d", len(ops)) + " 处破坏性操作，须用户显式勾选「允许清理已有服务」或改为只读冲突检查+assert 阻断：" + strings.Join(ops[:min(3, len(ops))], "；")
	}
	add("G7", "破坏性操作管控（默认禁止清理已有服务）", cleanupOK, cleanupDetail)

	r.PassAll = true
	for _, c := range r.Checks {
		if !c.Pass {
			r.PassAll = false
			break
		}
	}
	return r
}

func truth(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// SyntaxDryRun 将产物写入临时目录并调用 ansible-playbook --syntax-check。
// 不在门禁阶段对真实目标机执行 --check：--check 仍会连接目标机并触发 gather_facts/命令，
// 既可能误判，也无法发现环境类问题；真实环境由只读探测（internal/probe）负责。
// 未安装 ansible-playbook 时明确返回失败，绝不伪装通过。
func SyntaxDryRun(files map[string]string, _ bool) (bool, string) {
	bin := os.Getenv("OPDEPLOY_ANSIBLE_BIN")
	if bin == "" {
		var err error
		bin, err = exec.LookPath("ansible-playbook")
		if err != nil {
			return false, "未检测到 ansible-playbook：须在 Linux / WSL2 控制端执行语法检查"
		}
	}
	tmp, err := os.MkdirTemp("", "opdeploy-dryrun-*")
	if err != nil {
		return false, "创建语法检查临时目录失败: " + err.Error()
	}
	defer os.RemoveAll(tmp)
	for name, content := range files {
		path := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return false, err.Error()
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return false, err.Error()
		}
	}
	cmd := exec.Command(bin, "--syntax-check", "playbook.yml")
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Sprintf("syntax-check 失败: %s", strings.TrimSpace(string(out)))
	}
	return true, "ansible --syntax-check 通过"
}
