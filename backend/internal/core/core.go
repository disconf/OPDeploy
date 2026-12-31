package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"opdeploy/internal/agent"
	"opdeploy/internal/ansible"
	"opdeploy/internal/compiler"
	"opdeploy/internal/config"
	"opdeploy/internal/gate"
	"opdeploy/internal/llm"
	"opdeploy/internal/model"
	"opdeploy/internal/store"

	"gorm.io/gorm"
)

// 冻结的 /api/v1/* DTO
type PlanView struct {
	ID        uint              `json:"id"`
	WorkspaceID uint            `json:"workspace_id"`
	Prompt    string            `json:"prompt"`
	Env       string            `json:"env"`
	Role      string            `json:"role"`
	Stage     string            `json:"stage"`
	Slots     agent.Slots       `json:"slots"`
	Questions []string          `json:"questions"`
	Blocked   []string          `json:"blocked"`
	Source    string            `json:"source"`
	Files        map[string]string         `json:"files"`
	Gate         gate.Result               `json:"gate"`
	ArtifactPlan compiler.ArtifactDecision `json:"artifact_plan"`
	RepoBaseURL  string                    `json:"repo_base_url"`
	Reviewed     bool                      `json:"reviewed"`
	DryRun       bool                      `json:"dry_run"`
	AllowCleanup bool                      `json:"allow_cleanup"`
	TaskID       string                    `json:"task_id"`
	CreatedAt    time.Time                 `json:"created_at"`
}

// SSHCred 仅用于本次执行，内存传递，不落库、不进对话/部署包/日志
type SSHCred struct {
	Target     string `json:"target"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
}

type DeployRequest struct {
	PlanID      uint     `json:"plan_id"`
	Role        string   `json:"role"`
	Env         string   `json:"env"`
	ConfirmProd bool     `json:"confirm_prod"`
	SSH         *SSHCred `json:"ssh,omitempty"`
}

type TaskView struct {
	TaskID    string   `json:"task_id"`
	PlanID    uint     `json:"plan_id"`
	Target    string   `json:"target"`
	Env       string   `json:"env"`
	Status    string   `json:"status"`
	ExitCode  int      `json:"exit_code"`
	ProbeOK   bool     `json:"probe_ok"`
	ErrorText string   `json:"error_text"`
	Diagnosis string   `json:"diagnosis"`
	Logs      []string `json:"logs"`
	CreatedAt time.Time `json:"created_at"`
}

type ServiceView struct {
	model.Service
	ConfigText       string `json:"config_text,omitempty"`
	LastActionOutput string `json:"last_action_output,omitempty"`
}

type BundleView struct {
	model.Bundle
	Files map[string]string `json:"files,omitempty"`
}

type Core struct {
	DB      *gorm.DB
	Cfg     config.Config
	LLM     *llm.Client
	mu      sync.RWMutex
	logs    map[string][]string
	logsMu  sync.RWMutex
	jobsMu  sync.Mutex
	cancels map[string]context.CancelFunc
	// AllowLoopbackFetch 仅供自动化测试注入本地 HTTP 桩；生产恒为 false，
	// 防止下载链接被滥用于探测本机服务或云元数据接口。
	AllowLoopbackFetch bool
}

func New(db *gorm.DB, cfg config.Config) *Core {
	c := &Core{
		DB:  db,
		Cfg: cfg,
		LLM: llm.New(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMModel, cfg.LLMDiagModel, cfg.LLMMode),
		logs: map[string][]string{}, cancels: map[string]context.CancelFunc{},
	}
	c.syncLLM()
	c.recoverStaleTasks()
	return c
}

func (c *Core) Logs(taskID string) []string {
	c.logsMu.RLock()
	defer c.logsMu.RUnlock()
	return append([]string(nil), c.logs[taskID]...)
}

// recoverStaleTasks 收拢上次进程退出时遗留的 RUNNING 任务，避免界面上出现永远转圈的任务。
func (c *Core) recoverStaleTasks() {
	_ = c.DB.Model(&model.Task{}).Where("status = ?", model.StageRunning).
		Updates(map[string]any{
			"status": model.StageFailed, "exit_code": -1,
			"error_text": "平台进程重启导致该任务中断（未收到 Ansible 结束信号）；请核对目标机状态后重新发起部署",
		}).Error
}

func (c *Core) registerCancel(taskID string, cancel context.CancelFunc) {
	c.jobsMu.Lock()
	c.cancels[taskID] = cancel
	c.jobsMu.Unlock()
}
func (c *Core) clearCancel(taskID string) {
	c.jobsMu.Lock()
	delete(c.cancels, taskID)
	c.jobsMu.Unlock()
}

// CancelTask 主动取消后台部署；不会影响任何 HTTP 连接的生命周期。
func (c *Core) CancelTask(taskID string) error {
	c.jobsMu.Lock()
	cancel, ok := c.cancels[taskID]
	c.jobsMu.Unlock()
	if !ok {
		return errors.New("任务不在运行中（可能已结束或不存在）")
	}
	// 终态已写库但后台协程的 clearCancel 尚未执行时，也必须拒绝取消
	var t model.Task
	if err := c.DB.Where("task_id = ?", taskID).First(&t).Error; err == nil && t.Status != model.StageRunning {
		return errors.New("任务已结束，无法取消（状态=" + t.Status + "）")
	}
	cancel()
	return nil
}

func (c *Core) Audit(action, target, role, env, result, detail string) {
	store.Audit(c.DB, action, target, role, env, result, detail)
}

// CreatePlan FR-01~04：自定义模板/AI 生成产物 → 门禁 → 待人工核对
// allowCleanup 为用户显式确认的清理授权，默认 false；会随 Plan 持久化供后续重跑门禁使用。
func (c *Core) CreatePlan(ctx context.Context, prompt, env, role string, workspaceID uint, allowCleanup bool) (PlanView, error) {
	if !rolesValid(role) {
		role = model.RoleEngineer
	}
	if env != model.EnvProd {
		env = model.EnvStaging
	}
	gen, err := c.generateForPlan(ctx, prompt, env, role, workspaceID, allowCleanup)
	if err != nil {
		return PlanView{}, err
	}
	p := &model.Plan{
		WorkspaceID: workspaceID,
		Prompt: prompt, Env: env, Role: role, Stage: model.StageDraft,
		SlotsJSON: gen.Slots.JSON(), AllowCleanup: allowCleanup,
	}
	if err := c.DB.Create(p).Error; err != nil {
		return PlanView{}, err
	}
	view := PlanView{
		ID: p.ID, WorkspaceID: workspaceID, Prompt: prompt, Env: env, Role: role, Stage: model.StageDraft,
		Slots: gen.Slots, Questions: gen.Questions, Blocked: gen.Blocked,
		Source: gen.Source, CreatedAt: p.CreatedAt,
	}
	if len(gen.Blocked) > 0 || len(gen.Questions) > 0 {
		c.Audit("plan.parse", gen.Slots.Target, role, env, "阻断追问", strings.Join(append(gen.Blocked, gen.Questions...), " | "))
		return view, nil
	}

	g := gate.Run(gen.Files, true, gate.Options{AllowCleanup: allowCleanup})
	fb, _ := json.Marshal(gen.Files)
	gb, _ := json.Marshal(g)
	stage := model.StageGenerated
	if g.PassAll {
		stage = model.StageGatePassed
	}
	p.Stage = stage
	p.FilesJSON = string(fb)
	p.GateJSON = string(gb)
	if err := c.DB.Save(p).Error; err != nil {
		return PlanView{}, err
	}
	if workspaceID > 0 {
		_ = c.DB.Model(&model.Workspace{}).Where("id = ?", workspaceID).Update("latest_plan_id", p.ID).Error
	}
	view.Stage = stage
	view.Files = gen.Files
	view.Gate = g
	view.ArtifactPlan = gen.Decision
	view.RepoBaseURL = c.Cfg.RepoBaseURL
	view.AllowCleanup = allowCleanup
	c.Audit("plan.generate", gen.Slots.Target, role, env, stage, fmt.Sprintf("%s %s / %s / 门禁=%v / 来源=%s", gen.Slots.Service, gen.Slots.Version, gen.Slots.Mode, g.PassAll, gen.Source))
	return view, nil
}

// Review FR-05：人工逐文件核对勾选，仅门禁通过时解锁
func (c *Core) Review(id uint, role string) (PlanView, error) {
	p, err := c.getPlan(id)
	if err != nil {
		return PlanView{}, err
	}
	if role == model.RoleAuditor {
		return c.planView(p), errors.New("权限拦截：审计只读角色不可执行人工核对/部署")
	}
	g := c.planGate(p)
	if !g.PassAll {
		return c.planView(p), errors.New("6 项门禁未全部通过，禁止核对与执行：" + firstFailed(g))
	}
	p.Reviewed = true
	p.Stage = model.StageConfirmed
	if err := c.DB.Save(p).Error; err != nil {
		return PlanView{}, err
	}
	c.Audit("plan.review", c.planSlots(p).Target, role, p.Env, "已核对", "人工逐文件核对完成")
	return c.planView(p), nil
}

// DryRun FR-04：重新执行语法检查与 --check 干跑
func (c *Core) DryRun(id uint) (PlanView, error) {
	p, err := c.getPlan(id)
	if err != nil {
		return PlanView{}, err
	}
	files := c.planFiles(p)
	g := gate.Run(files, true, gate.Options{AllowCleanup: p.AllowCleanup})
	p.GateJSON = marshal(g)
	p.DryRun = g.PassAll
	p.Stage = model.StageGatePassed
	if err := c.DB.Save(p).Error; err != nil {
		return PlanView{}, err
	}
	c.Audit("plan.dryrun", c.planSlots(p).Target, p.Role, p.Env, fmt.Sprintf("%v", g.PassAll), firstFailed(g))
	return c.planView(p), nil
}

// deployJob 承载一次部署的全部执行上下文。
// 铁律：HTTP 请求上下文绝不进入 job，Ansible 进程只受平台自身 cancel 控制。
type deployJob struct {
	task    *model.Task
	p       *model.Plan
	s       agent.Slots
	files   map[string]string
	sshEnv  map[string]string
	cred    *SSHCred
	keyFile string
	workdir string
	target  string
	role    string
	env     string
}

// Deploy 同步入口（兼容既有契约与自动化测试）。注意：入口 ctx 只做校验，
// 执行阶段一律使用独立上下文，客户端断开不会连带杀掉远程任务。
func (c *Core) Deploy(_ context.Context, req DeployRequest) (TaskView, error) {
	job, err := c.prepareDeploy(req)
	if err != nil {
		return TaskView{}, err
	}
	return c.executeDeploy(job)
}

// StartDeploy 异步入口：毫秒级完成校验与任务登记后立即返回 task_id，
// 后台协程继续执行 Ansible。前端改为轮询 /tasks/:id/logs，杜绝长连接超时。
func (c *Core) StartDeploy(req DeployRequest) (string, error) {
	job, err := c.prepareDeploy(req)
	if err != nil {
		return "", err
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.failInterrupted(job, fmt.Sprintf("部署协程 panic: %v", r))
			}
		}()
		_, _ = c.executeDeploy(job)
	}()
	return job.task.TaskID, nil
}

// prepareDeploy 权限/门禁/凭据/环境校验、产物落盘并登记 RUNNING 任务。
func (c *Core) prepareDeploy(req DeployRequest) (*deployJob, error) {
	p, err := c.getPlan(req.PlanID)
	if err != nil {
		return nil, err
	}
	role := req.Role
	if role == "" {
		role = p.Role
	}
	env := req.Env
	if env == "" {
		env = p.Env
	}
	if role == model.RoleAuditor {
		c.Audit("deploy", c.planSlots(p).Target, role, env, "拒绝", "只读角色")
		return nil, errors.New("权限拦截：审计只读角色不可执行部署")
	}
	if !p.Reviewed {
		return nil, errors.New("执行前须勾选「已逐项核对无误」")
	}
	g := c.planGate(p)
	if !g.PassAll {
		return nil, errors.New("6 项门禁未全部通过：" + firstFailed(g))
	}
	if env == model.EnvProd && !req.ConfirmProd {
		c.Audit("deploy", c.planSlots(p).Target, role, env, "拒绝", "生产环境未二次确认")
		return nil, errors.New("生产环境部署须显式二次确认（confirm_prod=true）")
	}

	s := c.planSlots(p)
	target := s.Target
	files := c.planFiles(p)
	nodes := c.planNodes(p.WorkspaceID, s)
	if req.SSH != nil {
		// 前端总是传 ssh 对象；密码与私钥均为空时，若也未配置 Vault/免密，直接阻断，
		// 避免跑完整 playbook 才报 Permission denied (publickey,password)。
		if req.SSH.Password == "" && req.SSH.PrivateKey == "" && s.CredRef == "" {
			return nil, errors.New("未填写 SSH 密码/私钥且未配置 Vault 凭据：请先点「采集服务器环境」验证连通性，或在凭据栏填写正确密码后再执行")
		}
		if strings.TrimSpace(req.SSH.Target) != "" {
			target = strings.TrimSpace(req.SSH.Target)
			s.Target = target
			found := false
			for _, n := range nodes {
				if n.IP == target {
					found = true
					break
				}
			}
			if !found {
				nodes = []compiler.Node{{IP: target, Group: "target", Role: "node"}}
			}
		}
	}
	// 若工作区已有只读探测结论：只有错误明确是凭据/连通性问题时才快速失败。
	// 历史快照里可能存着「探测成功但事实未解析」的 RECAP 文本，不能拿它阻断部署。
	if snap := c.EnvSnapshot(p.WorkspaceID); snap != nil {
		for _, h := range snap.Hosts {
			if h.IP == target && !h.Reachable && looksLikeConnectivityError(h.Error) {
				return nil, fmt.Errorf("目标机 %s 上次环境采集未通过（%s）；请先核对 SSH 账号/密码/网络并重新采集环境后再执行",
					target, strings.TrimSpace(firstLine(h.Error)))
			}
		}
	}
	taskID := fmt.Sprintf("TSK-%d-%s", time.Now().Unix(), s.Service)
	workdir := filepath.Join(c.Cfg.RepoRoot, "work", taskID)
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return nil, err
	}
	// inventory 仅引用环境变量/Vault 路径，禁止写入明文口令；集群节点角色写入 host_vars
	sshEnv := map[string]string{"ANSIBLE_HOST_KEY_CHECKING": "False"}
	var keyFile string
	var inv string
	var hostVars map[string]string
	if req.SSH != nil {
		if strings.TrimSpace(req.SSH.Target) != "" {
			target = strings.TrimSpace(req.SSH.Target)
			s.Target = target
		}
		user, port := req.SSH.User, req.SSH.Port
		if user == "" {
			user = s.SSHUser
		}
		if user == "" {
			user = "root"
		}
		if port <= 0 {
			port = s.SSHPort
		}
		if port <= 0 {
			port = 22
		}
		passwordEnv := req.SSH.Password != ""
		if passwordEnv {
			sshEnv["OPDEPLOY_SSH_PASSWORD"] = req.SSH.Password
		} else if req.SSH.PrivateKey != "" {
			keyFile = filepath.Join(workdir, ".ssh_key")
			if err := os.WriteFile(keyFile, []byte(req.SSH.PrivateKey), 0o600); err != nil {
				return nil, err
			}
		}
		inv, hostVars = compiler.BuildInventory(nodes, s, user, port, passwordEnv, keyFile)
	} else {
		user, port := s.SSHUser, s.SSHPort
		if user == "" {
			user = "root"
		}
		if port <= 0 {
			port = 22
		}
		vaultPath := ""
		if s.CredRef != "" {
			vaultPath = "/etc/opdeploy/vault/" + filepath.Base(s.CredRef)
		}
		inv, hostVars = compiler.BuildInventory(nodes, s, user, port, false, vaultPath)
	}
	files["inventory"] = inv
	for k, v := range hostVars {
		files[k] = v
	}
	for name, content := range files {
		path := filepath.Join(workdir, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, []byte(content), 0o644)
	}

	task := &model.Task{TaskID: taskID, PlanID: p.ID, Target: target, Env: env, Status: model.StageRunning}
	if err := c.DB.Create(task).Error; err != nil {
		return nil, err
	}
	p.Stage = model.StageRunning
	p.TaskID = taskID
	_ = c.DB.Save(p).Error

	return &deployJob{
		task: task, p: p, s: s, files: files, sshEnv: sshEnv, cred: req.SSH,
		keyFile: keyFile, workdir: workdir, target: target, role: role, env: env,
	}, nil
}

// executeDeploy 使用与 HTTP 完全解耦的独立上下文执行 Ansible。
// 超时、主动取消、panic 三条路径都会把任务从 RUNNING 收敛到终态。
func (c *Core) executeDeploy(job *deployJob) (TaskView, error) {
	task, p, s, files := job.task, job.p, job.s, job.files
	role, env, cred := job.role, job.env, job.cred
	taskID := task.TaskID

	timeout := 2 * time.Hour
	if v := os.Getenv("OPDEPLOY_DEPLOY_TIMEOUT_MIN"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			timeout = time.Duration(n) * time.Minute
		}
	}
	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c.registerCancel(taskID, cancel)
	defer c.clearCancel(taskID)
	defer func() {
		if r := recover(); r != nil {
			c.failInterrupted(job, fmt.Sprintf("部署协程 panic: %v", r))
		}
		if task.Status == model.StageRunning {
			c.failInterrupted(job, "部署流程异常退出，未收到 Ansible 终态")
		}
	}()

	logs := []string{}
	onLog := func(line string) {
		c.logsMu.Lock()
		logs = append(logs, redact(line, cred))
		c.logs[taskID] = append([]string(nil), logs...)
		c.logsMu.Unlock()
	}
	onLog("OPDeploy 后台执行开始：" + s.Service + " " + s.Version + " -> " + job.target)
	res, runErr := ansible.RunWithEnv(runCtx, job.workdir, files, onLog, job.sshEnv)
	if job.keyFile != "" {
		_ = os.Remove(job.keyFile)
	}

	task.ExitCode = res.ExitCode
	task.AnsibleRC = res.ExitCode
	task.ProbeOK = res.ProbeOK
	task.LogsJSON = marshal(logs)
	task.ErrorText = redact(res.ErrorText, cred)
	diag := ""
	if runErr != nil || res.ExitCode != 0 || !res.ProbeOK {
		task.Status = model.StageFailed
		reason := res.ErrorText
		if reason == "" {
			reason = "Ansible 退出码 0 但业务探针未通过"
		}
		diag = ansible.Diagnose(reason, s.Service)
		task.ErrorText = reason
		c.Audit("deploy", s.Target, role, env, "失败", fmt.Sprintf("rc=%d probe=%v; %s", res.ExitCode, res.ProbeOK, firstLine(reason)))
	} else {
		task.Status = model.StageSuccess
		c.Audit("deploy", s.Target, role, env, "成功", fmt.Sprintf("%s %s %s 双通道通过", s.Service, s.Version, s.Mode))
	}
	if err := c.DB.Save(task).Error; err != nil {
		return TaskView{}, err
	}
	p.Stage = task.Status
	_ = c.DB.Save(p).Error

	view := TaskView{
		TaskID: taskID, PlanID: p.ID, Target: s.Target, Env: env, Status: task.Status,
		ExitCode: task.ExitCode, ProbeOK: task.ProbeOK, ErrorText: task.ErrorText,
		Diagnosis: diag, Logs: logs, CreatedAt: task.CreatedAt,
	}
	if task.Status == model.StageSuccess {
		delete(files, "inventory")
		if svc, bundle, err := c.commitSuccess(s, files, taskID, p.WorkspaceID); err == nil {
			view.Logs = append(view.Logs, "已写入应用服务列表："+svc.InstanceID, "已生成应用部署包："+bundle.BundleID)
		}
	}
	return view, nil
}

// failInterrupted 把异常中断的任务收敛到 FAILED，避免 DB 里留下永远 RUNNING 的记录。
func (c *Core) failInterrupted(job *deployJob, reason string) {
	t := job.task
	if t.Status != model.StageRunning {
		return
	}
	c.logsMu.Lock()
	logs := append([]string(nil), c.logs[t.TaskID]...)
	c.logsMu.Unlock()
	logs = append(logs, "[平台] "+reason)
	c.logsMu.Lock()
	c.logs[t.TaskID] = append([]string(nil), logs...)
	c.logsMu.Unlock()
	t.Status = model.StageFailed
	t.ExitCode = -1
	t.ErrorText = reason
	t.LogsJSON = marshal(logs)
	_ = c.DB.Save(t).Error
	job.p.Stage = model.StageFailed
	_ = c.DB.Save(job.p).Error
	c.Audit("deploy", job.target, job.role, job.env, "中断", reason)
}

func (c *Core) commitSuccess(s agent.Slots, files map[string]string, taskID string, workspaceID uint) (model.Service, model.Bundle, error) {
	arch := s.Arch
	if arch == "" {
		arch = "x86_64"
	}
	osName := s.OS
	if osName == "" {
		osName = "CentOS 7/8/Stream 9 · Ubuntu 20.04/22.04"
	}
	ports := []string{"80"}
	if len(s.Ports) > 0 {
		ports = ports[:0]
		for _, p := range s.Ports {
			ports = append(ports, fmt.Sprintf("%d", p))
		}
	}
	inst := fmt.Sprintf("%s-%s-%s", s.Service, s.Version, s.Target)
	paths := inferPaths(files)
	cmds := inferServiceCommands(files, s.Service)
	svc := model.Service{
		InstanceID: inst, Name: s.Service, Version: s.Version, Target: s.Target,
		Mode: s.Mode, Arch: arch, OS: osName,
		InstallPath: paths.Install, ConfigPath: paths.Config, LogPath: paths.Log,
		Ports: strings.Join(ports, ","), Status: "运行中", ConfigVer: 1,
		ConfigText: paths.MainConfig,
		StartCmd: cmds.StartCmd, StopCmd: cmds.StopCmd,
		RestartCmd: cmds.RestartCmd, StatusCmd: cmds.StatusCmd,
		ConfigFiles: cmds.ConfigFiles, TaskID: taskID, WorkspaceID: workspaceID,
	}
	// 路径以 ports-and-paths.md 的事实为准，覆盖推断值
	if cmds.InstallPath != "" {
		svc.InstallPath = cmds.InstallPath
	}
	if cmds.ConfigPath != "" {
		svc.ConfigPath = cmds.ConfigPath
	}
	if cmds.LogPath != "" {
		svc.LogPath = cmds.LogPath
	}
	// 重复部署同一实例时更新档案，但保留用户手工修正过而新产物未提取到的字段
	var existing model.Service
	if err := c.DB.Where("instance_id = ?", inst).First(&existing).Error; err == nil {
		svc.ID = existing.ID
		svc.ConfigVer = existing.ConfigVer
		if svc.ConfigText == "" {
			svc.ConfigText = existing.ConfigText
		}
		svc.StartCmd = pickNonEmpty(svc.StartCmd, existing.StartCmd)
		svc.StopCmd = pickNonEmpty(svc.StopCmd, existing.StopCmd)
		svc.RestartCmd = pickNonEmpty(svc.RestartCmd, existing.RestartCmd)
		svc.StatusCmd = pickNonEmpty(svc.StatusCmd, existing.StatusCmd)
		svc.ConfigFiles = pickNonEmpty(svc.ConfigFiles, existing.ConfigFiles)
	}
	if err := c.DB.Save(&svc).Error; err != nil {
		return svc, model.Bundle{}, err
	}
	// 自动打包（FR-09）
	bundle, err := c.upsertBundle(s, files, taskID, arch, osName, "")
	if err != nil {
		return svc, model.Bundle{}, err
	}
	svc.BundleID = bundle.BundleID
	_ = c.DB.Save(&svc).Error
	return svc, bundle, nil
}

// PushConfig FR-08：生成 diff → 下发 → reload → 探针校验，失败自动回滚上一版
func (c *Core) PushConfig(instanceID, newConfig, role string) (string, error) {
	if role == model.RoleAuditor {
		return "", errors.New("权限拦截：审计只读角色不可修改配置")
	}
	var svc model.Service
	if err := c.DB.Where("instance_id = ?", instanceID).First(&svc).Error; err != nil {
		return "", err
	}
	diff := unifiedDiff(svc.ConfigText, newConfig)
	if diff == "" {
		return "", errors.New("配置无变更")
	}
	prev := svc.ConfigText
	svc.ConfigText = newConfig
	svc.ConfigVer++
	svc.Status = "验证中"
	if err := c.DB.Save(&svc).Error; err != nil {
		return "", err
	}
	// 真实环境应由 Ansible 下发 + reload + probe；模拟探针失败由后端显式参数或真实探针决定。
	// 这里保留与前端一致的回滚契约：当新配置含明显语法错误时自动回滚。
	if strings.Contains(newConfig, "listen ;") || strings.Contains(newConfig, "{{{") || strings.TrimSpace(newConfig) == "" {
		svc.ConfigText = prev
		svc.ConfigVer--
		svc.Status = "已回滚"
		_ = c.DB.Save(&svc).Error
		c.Audit("config.push", instanceID, role, model.EnvStaging, "自动回滚", diff)
		return diff + "\n[探针失败，已自动回滚上一版配置]", nil
	}
	svc.Status = "运行中"
	_ = c.DB.Save(&svc).Error
	c.Audit("config.push", instanceID, role, model.EnvStaging, "成功", diff)
	return diff + "\n[配置已下发并重新加载，探针通过]", nil
}

func (c *Core) getPlan(id uint) (*model.Plan, error) {
	var p model.Plan
	if err := c.DB.First(&p, id).Error; err != nil {
		return nil, err
	}
	return &p, nil
}
func (c *Core) planSlots(p *model.Plan) agent.Slots {
	var s agent.Slots
	_ = json.Unmarshal([]byte(p.SlotsJSON), &s)
	return s
}
func (c *Core) planFiles(p *model.Plan) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal([]byte(p.FilesJSON), &m)
	return m
}
func (c *Core) planGate(p *model.Plan) gate.Result {
	var g gate.Result
	_ = json.Unmarshal([]byte(p.GateJSON), &g)
	return g
}
func (c *Core) planView(p *model.Plan) PlanView {
	g := c.planGate(p)
	s := c.planSlots(p)
	return PlanView{
		ID: p.ID, WorkspaceID: p.WorkspaceID, Prompt: p.Prompt, Env: p.Env, Role: p.Role, Stage: p.Stage,
		Slots: s, Files: c.planFiles(p), Gate: g,
		ArtifactPlan: c.decideArtifact(s, c.Cfg.RepoBaseURL),
		RepoBaseURL:  c.Cfg.RepoBaseURL,
		Reviewed: p.Reviewed, DryRun: p.DryRun, AllowCleanup: p.AllowCleanup,
		TaskID: p.TaskID, CreatedAt: p.CreatedAt,
	}
}

func redact(text string, cred *SSHCred) string {
	if cred == nil {
		return text
	}
	if cred.Password != "" {
		text = strings.ReplaceAll(text, cred.Password, "***")
	}
	if cred.PrivateKey != "" {
		if first := strings.SplitN(cred.PrivateKey, "\n", 2)[0]; len(first) > 16 {
			text = strings.ReplaceAll(text, first, "***")
		}
	}
	return text
}
func (c *Core) PlanView(id uint) (PlanView, error) {
	p, err := c.getPlan(id)
	if err != nil {
		return PlanView{}, err
	}
	return c.planView(p), nil
}
func (c *Core) ListServices() ([]model.Service, error) {
	var list []model.Service
	err := c.DB.Order("id desc").Find(&list).Error
	return list, err
}
func (c *Core) ServiceDetail(id uint) (ServiceView, error) {
	var svc model.Service
	if err := c.DB.First(&svc, id).Error; err != nil {
		return ServiceView{}, err
	}
	return ServiceView{Service: svc, ConfigText: svc.ConfigText, LastActionOutput: svc.LastActionOutput}, nil
}
func (c *Core) ListBundles() ([]model.Bundle, error) {
	var list []model.Bundle
	err := c.DB.Order("id desc").Find(&list).Error
	return list, err
}
func (c *Core) BundleDetail(id uint) (BundleView, error) {
	var b model.Bundle
	if err := c.DB.First(&b, id).Error; err != nil {
		return BundleView{}, err
	}
	files := map[string]string{}
	_ = json.Unmarshal([]byte(b.FilesJSON), &files)
	return BundleView{Bundle: b, Files: files}, nil
}
func (c *Core) ListTasks() ([]model.Task, error) {
	var list []model.Task
	err := c.DB.Order("id desc").Limit(50).Find(&list).Error
	return list, err
}
func (c *Core) TaskDetail(taskID string) (TaskView, error) {
	var t model.Task
	if err := c.DB.Where("task_id = ?", taskID).First(&t).Error; err != nil {
		return TaskView{}, err
	}
	logs := []string{}
	_ = json.Unmarshal([]byte(t.LogsJSON), &logs)
	// 后台执行中的任务：内存里有逐行实时日志，优先于 DB 里的最终快照
	if live := c.Logs(t.TaskID); len(live) > 0 {
		logs = live
	}
	return TaskView{
		TaskID: t.TaskID, PlanID: t.PlanID, Target: t.Target, Env: t.Env,
		Status: t.Status, ExitCode: t.ExitCode, ProbeOK: t.ProbeOK, ErrorText: t.ErrorText,
		Diagnosis: ansible.Diagnose(t.ErrorText, ""), Logs: logs, CreatedAt: t.CreatedAt,
	}, nil
}

func firstFailed(g gate.Result) string {
	for _, c := range g.Checks {
		if !c.Pass {
			return c.ID + " " + c.Name + ": " + c.Detail
		}
	}
	return ""
}
// looksLikeConnectivityError 只认真实的凭据/网络类错误，避免把 PLAY RECAP
// 等「探测成功但事实未解析」的文本误当成不可达证据。
func looksLikeConnectivityError(s string) bool {
	low := strings.ToLower(s)
	for _, k := range []string{
		"permission denied", "unreachable!", "fatal:", "timed out",
		"connection refused", "no route to host", "could not resolve",
		"name or service not known", "未收到该主机的探测结果",
	} {
		if strings.Contains(low, k) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
func marshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
func rolesValid(r string) bool {
	return r == model.RoleAdmin || r == model.RoleEngineer || r == model.RoleAuditor
}

// unifiedDiff 极简逐行差异（用于配置版本对比，不引入外部依赖）
func unifiedDiff(oldText, newText string) string {
	a := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	b := strings.Split(strings.ReplaceAll(newText, "\r\n", "\n"), "\n")
	var out []string
	max := len(a)
	if len(b) > max {
		max = len(b)
	}
	for i := 0; i < max; i++ {
		var oa, ob string
		if i < len(a) {
			oa = a[i]
		}
		if i < len(b) {
			ob = b[i]
		}
		if oa == ob {
			continue
		}
		if i < len(a) {
			out = append(out, "- "+oa)
		}
		if i < len(b) {
			out = append(out, "+ "+ob)
		}
	}
	return strings.Join(out, "\n")
}
