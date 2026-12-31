package ansible

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

var ErrRuntimeMissing = errors.New("未检测到 ansible-playbook：须在 Linux / WSL2 控制端运行，Windows 原生不支持 Ansible 控制节点")

var (
	jsonCallbackOnce sync.Once
	jsonCallbackOK   bool
)

// hasJSONCallback 探测控制端是否带有 json stdout callback。
// Debian/Ubuntu 的 ansible-core 打包可能不含 json 插件，此时须降级为默认 callback，
// 否则 ansible-playbook 会直接报 "Invalid callback for stdout specified: json"。
func hasJSONCallback() bool {
	jsonCallbackOnce.Do(func() {
		if os.Getenv("OPDEPLOY_ANSIBLE_BIN") != "" {
			jsonCallbackOK = true
			return
		}
		// ansible-doc 找不到插件时也可能返回 0，必须检查输出
		out, err := exec.Command("ansible-doc", "-t", "callback", "json").CombinedOutput()
		text := string(out)
		jsonCallbackOK = err == nil && !strings.Contains(text, "was not found") && !strings.Contains(text, "ERROR!")
	})
	return jsonCallbackOK
}

// Result Ansible 执行 + 任务级解析结果
type Result struct {
	ExitCode   int      `json:"exit_code"`
	ProbeOK    bool     `json:"probe_ok"`
	ErrorText  string   `json:"error_text"`
	TaskLines  []string `json:"task_lines"`
	RawOutput  string   `json:"raw_output"`
}

type callbackHost struct {
	Failed  bool   `json:"failed"`
	Changed bool   `json:"changed"`
	Msg     string `json:"msg"`
}
type callbackTask struct {
	Task struct {
		Name string `json:"name"`
	} `json:"task"`
	Hosts map[string]callbackHost `json:"hosts"`
}
type callbackPlay struct {
	Tasks []callbackTask `json:"tasks"`
}
type callbackDoc struct {
	Plays []callbackPlay `json:"plays"`
	Stats map[string]struct {
		Failures int `json:"failures"`
		OK       int `json:"ok"`
	} `json:"stats"`
}

// Run 执行 playbook 并解析 ANSIBLE_STDOUT_CALLBACK=json 的任务级输出。
// 业务探针由 playbook 内 ⑤ 存活性检查任务完成，平台做双通道判定：
// 退出码 0 且「存活性检查」任务在所有主机上 ok 且无 failed。
func Run(ctx context.Context, workdir string, files map[string]string, onLog func(string)) (Result, error) {
	return RunWithEnv(ctx, workdir, files, onLog, nil)
}

// RunWithEnv 在执行进程级别注入凭据（如 OPDEPLOY_SSH_PASSWORD），口令不落盘。
func RunWithEnv(ctx context.Context, workdir string, files map[string]string, onLog func(string), extraEnv map[string]string) (Result, error) {
	bin := os.Getenv("OPDEPLOY_ANSIBLE_BIN")
	if bin == "" {
		var err error
		bin, err = exec.LookPath("ansible-playbook")
		if err != nil {
			return Result{ExitCode: 127, ErrorText: ErrRuntimeMissing.Error()}, ErrRuntimeMissing
		}
	}
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return Result{}, err
	}
	for name, content := range files {
		p := filepath.Join(workdir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return Result{}, err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return Result{}, err
		}
	}
	cmd := exec.CommandContext(ctx, bin, "-i", "inventory", "playbook.yml")
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(), "ANSIBLE_FORCE_COLOR=0")
	if hasJSONCallback() {
		cmd.Env = append(cmd.Env, "ANSIBLE_STDOUT_CALLBACK=json")
	}
	for k, v := range extraEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	// 生成最小化 inventory（目标机 IP 由上层写入 inventory 文件）
	inv := filepath.Join(workdir, "inventory")
	if _, err := os.Stat(inv); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(inv, []byte("[target]\n127.0.0.1\n"), 0o644); err != nil {
			return Result{}, err
		}
	}

	// 流式读取：不能用 CombinedOutput()，否则整个 playbook 期间后端零输出，
	// 反向代理 / 浏览器会因读超时断连，且日志要等进程结束才可见。
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return Result{ExitCode: 127, ErrorText: "启动 ansible-playbook 失败: " + err.Error()}, err
	}
	waitCh := make(chan error, 1)
	go func() {
		werr := cmd.Wait()
		_ = pw.Close() // 关闭写端让读取端收到 EOF，避免 Wait 与扫描互相等待
		waitCh <- werr
	}()

	const maxRaw = 4 << 20 // 原始输出最多保留 4MB，防止大日志撑爆 DB
	const maxLogLines = 5000
	var raw strings.Builder
	lines := 0
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if lines < maxLogLines && onLog != nil {
			onLog(line)
		} else if lines == maxLogLines && onLog != nil {
			onLog("...[日志行数超过 5000，后续内容不再逐行展示]")
		}
		lines++
		if raw.Len() < maxRaw {
			raw.WriteString(line)
			raw.WriteByte('\n')
		}
	}
	scanErr := sc.Err()
	waitErr := <-waitCh
	_ = pr.Close()
	rawStr := raw.String()

	res := Result{RawOutput: rawStr}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
		}
		res.ErrorText = strings.TrimSpace(rawStr)
		if res.ErrorText == "" {
			res.ErrorText = "ansible-playbook 执行被中断: " + waitErr.Error()
		}
		if ctx.Err() != nil || strings.Contains(waitErr.Error(), "signal: killed") || strings.Contains(waitErr.Error(), "signal: terminated") {
			res.ErrorText += "\n[平台判定] ansible-playbook 被信号终止或执行上下文取消，日志在某个任务中间截断，远端任务可能停在半完成状态；请核对目标机后再重跑。"
		}
	} else {
		res.ExitCode = 0
	}
	if scanErr != nil && res.ErrorText == "" {
		res.ErrorText = "读取 ansible-playbook 输出失败: " + scanErr.Error()
		if res.ExitCode == 0 {
			res.ExitCode = -1
		}
	}

	// 解析 JSON callback；若目标机使用默认 callback，仍以退出码+任务名文本做兜底判定。
	var cb callbackDoc
	if json.Unmarshal([]byte(rawStr), &cb) == nil && len(cb.Plays) > 0 {
		probeSeen, probeOK, failedTasks := false, true, []string{}
		for _, pl := range cb.Plays {
			for _, tk := range pl.Tasks {
				name := tk.Task.Name
				res.TaskLines = append(res.TaskLines, name)
				taskFailed := false
				for _, h := range tk.Hosts {
					if h.Failed {
						taskFailed = true
						failedTasks = append(failedTasks, name+": "+h.Msg)
					}
				}
				if strings.Contains(name, "存活性检查") {
					probeSeen = true
					if taskFailed {
						probeOK = false
					}
				}
			}
		}
		res.ProbeOK = res.ExitCode == 0 && probeSeen && probeOK && len(failedTasks) == 0
		if len(failedTasks) > 0 {
			res.ErrorText = strings.Join(failedTasks, "\n")
		}
	} else {
		// 默认 callback 文本兜底：退出码 0、出现存活性检查任务、recap 无失败
		res.ProbeOK = res.ExitCode == 0 &&
			strings.Contains(rawStr, "存活性检查") &&
			strings.Contains(rawStr, "failed=0") &&
			!strings.Contains(rawStr, "FAILED!")
	}
	return res, nil
}

// Diagnose 失败诊断：输出原始报错 + 根因假设 + 建议，生产环境只给建议不自动重跑。
func Diagnose(errText, service string) string {
	lines := strings.Split(strings.TrimSpace(errText), "\n")
	if len(lines) > 12 {
		lines = lines[:12]
	}
	head := strings.Join(lines, "\n")
	hint := "建议核对目标机连通性、SSH 密钥与 Vault 引用、内网仓库制品及 sha256"
	switch {
	case strings.Contains(errText, "被信号终止或执行上下文取消") || strings.Contains(errText, "signal: killed") || strings.Contains(errText, "context canceled"):
		hint = "执行被中途强杀（典型现象：平台报 504/505 或连接直接断开，日志停在某个 yum/apt/编译任务中间、没有 PLAY RECAP、rc=-1）。根因是旧版把 Ansible 进程绑在 HTTP 请求上下文上，客户端或 Nginx 一断连就 SIGKILL 了控制端进程并关闭 SSH 通道，远端任务随之结束。现已改为后台独立上下文执行 + 实时日志，请重新发起部署；重跑前先核对目标机上是否有半安装的包/残留进程"
	case strings.Contains(errText, "504") || strings.Contains(errText, "Gateway Timeout") || strings.Contains(errText, "505"):
		hint = "反向代理读超时：旧版部署请求同步阻塞且执行期间无输出，Nginx proxy_read_timeout 到期后返回网关错误并断开连接，进而杀掉 Ansible。现已改为 /deploy/async 异步任务 + 轮询日志，不会再有长连接超时"
	case strings.Contains(errText, "exec format error"):
		hint = "架构不匹配：目标机 CPU 架构与制品架构不一致，改用对应架构制品或 Buildx 多架构镜像，勿强拉"
	case strings.Contains(errText, "sha256"):
		hint = "制品校验和不一致：重新从可信源回灌仓库并更新 catalog.json 中的 sha256"
	case strings.Contains(errText, "404") || strings.Contains(errText, "get_url"):
		hint = "本地仓库缺少该版本/架构制品：先公网下载并回灌仓库，再重新部署"
	case strings.Contains(errText, "nginx -t") || strings.Contains(errText, "syntax"):
		hint = "配置语法错误：检查 nginx.conf.j2 渲染结果与证书路径"
	case strings.Contains(errText, "未成功安装锁定版本"):
		hint = "版本锁定断言未通过：目标机可能已有非包管理器安装的旧版本服务占用二进制或端口，或公网源不可达；先备份清理旧版本或把匹配版本制品回灌到软件仓库再重跑"
	case strings.Contains(errText, "UNREACHABLE") || strings.Contains(errText, "Permission denied (publickey,password)"):
		hint = "SSH 认证失败或主机不可达：这是凭据/网络问题，不是 playbook 问题。请点击「采集服务器环境」核对 SSH 用户、密码/私钥与端口，探测通过后再执行部署"
	case strings.Contains(errText, "repodata/repomd.xml") || strings.Contains(errText, "No more mirrors to try") || strings.Contains(errText, "Connection timed out"):
		hint = "目标机 yum/apt 源超时：先「采集服务器环境」查看源状态与公网出口；无外网时把匹配版本 rpm 回灌平台软件仓库，不要让 playbook 配置不可达的官方源"
	case strings.Contains(errText, "Cannot assign requested address") || strings.Contains(errText, "2a05:"):
		hint = "目标机优先解析了 IPv6 但无 IPv6 出口：在 /etc/yum.conf 增加 ip_resolve=4 或修正 DNS，再重新采集环境并生成产物"
	case strings.Contains(errText, "The requested handler"):
		hint = "notify 引用了不存在的 handler：核对 handlers 名称大小写与 roles/<服务>/handlers/main.yml 定义；平台 G6 预检已覆盖此类问题"
	case strings.Contains(errText, "Conditional is marked as unsafe"):
		hint = "Ansible 2.14 判定 when/assert 条件 unsafe：去掉字符串字面量与变量比较时多余的引号，直接写 var == 'x86_64'"
	}
	return fmt.Sprintf("原始报错（摘录）：\n%s\n\n根因假设：%s\n建议 diff：由人工核对后修改对应变量/制品，生产环境不自动重跑。", head, hint)
}
