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
	"time"

	"opdeploy/internal/ansible"
	"opdeploy/internal/model"
)

// ServiceActionRequest 启停/状态操作；凭据仅在请求内存与进程环境变量中出现。
type ServiceActionRequest struct {
	Action string  `json:"action"`
	SSH    SSHCred `json:"ssh"`
}

type ServiceActionResult struct {
	InstanceID string   `json:"instance_id"`
	Action     string   `json:"action"`
	Command    string   `json:"command"`
	ExitCode   int      `json:"exit_code"`
	Status     string   `json:"status"`
	Output     string   `json:"output"`
	Logs       []string `json:"logs"`
}

var serviceActions = map[string]string{
	"start":   "启动",
	"stop":    "关闭",
	"restart": "重启",
	"status":  "状态检查",
}

// ServiceAction 在服务档案记录的目标机上执行单条服务管理命令。
// 使用与 HTTP 请求解耦的独立上下文，客户端断开不会杀掉远端命令。
func (c *Core) ServiceAction(id uint, req ServiceActionRequest, role string) (ServiceActionResult, error) {
	label, ok := serviceActions[req.Action]
	if !ok {
		return ServiceActionResult{}, errors.New("不支持的操作，仅允许 start/stop/restart/status")
	}
	if role == model.RoleAuditor {
		return ServiceActionResult{}, errors.New("权限拦截：审计只读角色不可执行服务操作")
	}
	var svc model.Service
	if err := c.DB.First(&svc, id).Error; err != nil {
		return ServiceActionResult{}, fmt.Errorf("服务档案不存在: %w", err)
	}
	cmd := commandFor(&svc, req.Action)
	if cmd == "" {
		return ServiceActionResult{}, fmt.Errorf("服务档案未记录「%s」命令；请在「详情」中补录，或点「从部署包重新提取」", label)
	}
	if err := ValidateServiceCommand(cmd); err != nil {
		return ServiceActionResult{}, fmt.Errorf("服务档案中的命令不安全: %w", err)
	}
	cred := req.SSH
	if cred.Target == "" {
		cred.Target = svc.Target
	}
	if cred.Port <= 0 {
		cred.Port = 22
	}
	if strings.TrimSpace(cred.User) == "" {
		return ServiceActionResult{}, errors.New("请输入 SSH 用户名")
	}
	if cred.Password == "" && strings.TrimSpace(cred.PrivateKey) == "" {
		return ServiceActionResult{}, errors.New("请输入 SSH 密码或私钥后再执行")
	}
	if cred.Target == "" {
		return ServiceActionResult{}, errors.New("服务档案缺少目标机 IP")
	}

	workdir := filepath.Join(c.Cfg.RepoRoot, "work",
		fmt.Sprintf("OPS-%d-%d-%s", time.Now().UnixNano(), id, req.Action))
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return ServiceActionResult{}, err
	}
	defer os.RemoveAll(workdir)

	sshEnv := map[string]string{"ANSIBLE_HOST_KEY_CHECKING": "False"}
	invVars := ""
	if cred.Password != "" {
		sshEnv["OPDEPLOY_SSH_PASSWORD"] = cred.Password
		invVars = "ansible_password={{ lookup('env', 'OPDEPLOY_SSH_PASSWORD') }}"
	} else {
		keyFile := filepath.Join(workdir, ".ssh_key")
		if err := os.WriteFile(keyFile, []byte(cred.PrivateKey), 0o600); err != nil {
			return ServiceActionResult{}, err
		}
		invVars = "ansible_ssh_private_key_file=" + keyFile
	}
	inventory := fmt.Sprintf("[target]\n%s ansible_user=%s ansible_port=%d ansible_ssh_host_key_checking=False\n[target:vars]\n%s\n",
		cred.Target, strings.TrimSpace(cred.User), cred.Port, invVars)
	playbook := fmt.Sprintf(`---
- name: OPDeploy service %s
  hosts: target
  gather_facts: false
  tasks:
    - name: 执行服务%s命令
      command: %s
      register: op_result
      changed_when: true
    - name: 输出命令结果
      debug:
        msg: "{{ op_result.stdout_lines + op_result.stderr_lines }}"
`, label, label, strconv.Quote(cmd))
	files := map[string]string{"inventory": inventory, "playbook.yml": playbook}

	logs := []string{}
	onLog := func(line string) {
		logs = append(logs, redact(line, &cred))
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	res, err := ansible.RunWithEnv(runCtx, workdir, files, onLog, sshEnv)
	output := redact(res.RawOutput, &cred)
	if len(output) > 8000 {
		output = output[len(output)-8000:]
	}
	if err != nil {
		output += "\n" + err.Error()
	}
	result := ServiceActionResult{
		InstanceID: svc.InstanceID, Action: req.Action, Command: cmd,
		ExitCode: res.ExitCode, Status: svc.Status, Output: output, Logs: logs,
	}

	// 只在命令成功时改写服务状态；状态检查按输出判定，绝不伪造成功
	if res.ExitCode == 0 && err == nil {
		switch req.Action {
		case "start", "restart":
			svc.Status = "运行中"
		case "stop":
			svc.Status = "已停止"
		case "status":
			svc.Status = statusFromOutput(output)
		}
	}
	now := time.Now()
	svc.LastAction = req.Action
	svc.LastActionAt = &now
	svc.LastActionBy = role
	svc.LastActionOutput = output
	_ = c.DB.Save(&svc).Error
	result.Status = svc.Status

	outcome := "成功"
	if res.ExitCode != 0 || err != nil {
		outcome = "失败"
	}
	env := model.EnvProd
	var t model.Task
	if svc.TaskID != "" && c.DB.Where("task_id = ?", svc.TaskID).First(&t).Error == nil && t.Env != "" {
		env = t.Env
	}
	c.Audit("service."+req.Action, svc.Target, role, env,
		outcome, fmt.Sprintf("%s %s: %s", label, svc.InstanceID, cmd))
	return result, nil
}

func commandFor(svc *model.Service, action string) string {
	switch action {
	case "start":
		return svc.StartCmd
	case "stop":
		return svc.StopCmd
	case "restart":
		return svc.RestartCmd
	case "status":
		return svc.StatusCmd
	}
	return ""
}

func statusFromOutput(output string) string {
	low := strings.ToLower(output)
	switch {
	case strings.Contains(low, "active (running)") || strings.Contains(low, "is running"):
		return "运行中"
	case strings.Contains(low, "inactive") || strings.Contains(low, "dead") || strings.Contains(low, "not running"):
		return "已停止"
	}
	return "未知"
}

// ServiceCommandsRequest 手工补录/修正 CMDB 命令与配置路径。
type ServiceCommandsRequest struct {
	StartCmd    string `json:"start_cmd"`
	StopCmd     string `json:"stop_cmd"`
	RestartCmd  string `json:"restart_cmd"`
	StatusCmd   string `json:"status_cmd"`
	ConfigFiles string `json:"config_files"`
	ConfigPath  string `json:"config_path"`
}

func (c *Core) UpdateServiceCommands(id uint, req ServiceCommandsRequest, role string) (model.Service, error) {
	if role == model.RoleAuditor {
		return model.Service{}, errors.New("权限拦截：审计只读角色不可修改服务档案")
	}
	var svc model.Service
	if err := c.DB.First(&svc, id).Error; err != nil {
		return model.Service{}, err
	}
	for name, cmd := range map[string]string{
		"启动": req.StartCmd, "关闭": req.StopCmd, "重启": req.RestartCmd, "状态检查": req.StatusCmd,
	} {
		if strings.TrimSpace(cmd) != "" {
			if err := ValidateServiceCommand(cmd); err != nil {
				return model.Service{}, fmt.Errorf("%s命令校验失败: %w", name, err)
			}
		}
	}
	svc.StartCmd = strings.TrimSpace(req.StartCmd)
	svc.StopCmd = strings.TrimSpace(req.StopCmd)
	svc.RestartCmd = strings.TrimSpace(req.RestartCmd)
	svc.StatusCmd = strings.TrimSpace(req.StatusCmd)
	if req.ConfigFiles != "" {
		svc.ConfigFiles = req.ConfigFiles
	}
	if req.ConfigPath != "" {
		svc.ConfigPath = req.ConfigPath
	}
	if err := c.DB.Save(&svc).Error; err != nil {
		return model.Service{}, err
	}
	c.Audit("service.commands", svc.Target, role, model.EnvProd, "成功", "更新 "+svc.InstanceID+" 启停命令与配置路径")
	return svc, nil
}

// RebuildServiceCommands 从关联部署包的 commands.sh / ports-and-paths.md 重新提取，供存量档案补齐。
func (c *Core) RebuildServiceCommands(id uint, role string) (model.Service, error) {
	if role == model.RoleAuditor {
		return model.Service{}, errors.New("权限拦截：审计只读角色不可修改服务档案")
	}
	var svc model.Service
	if err := c.DB.First(&svc, id).Error; err != nil {
		return model.Service{}, err
	}
	var b model.Bundle
	if err := c.DB.Where("bundle_id = ?", svc.BundleID).First(&b).Error; err != nil {
		return model.Service{}, errors.New("未找到关联部署包，无法重新提取命令")
	}
	files := map[string]string{}
	if err := json.Unmarshal([]byte(b.FilesJSON), &files); err != nil {
		return model.Service{}, err
	}
	cmds := inferServiceCommands(files, svc.Name)
	if cmds.StartCmd == "" && cmds.StopCmd == "" {
		return model.Service{}, errors.New("部署包中未找到可识别的启停命令，请手工补录")
	}
	svc.StartCmd = pickNonEmpty(cmds.StartCmd, svc.StartCmd)
	svc.StopCmd = pickNonEmpty(cmds.StopCmd, svc.StopCmd)
	svc.RestartCmd = pickNonEmpty(cmds.RestartCmd, svc.RestartCmd)
	svc.StatusCmd = pickNonEmpty(cmds.StatusCmd, svc.StatusCmd)
	if cmds.ConfigFiles != "" {
		svc.ConfigFiles = cmds.ConfigFiles
	}
	if cmds.ConfigPath != "" {
		svc.ConfigPath = cmds.ConfigPath
	}
	if cmds.LogPath != "" {
		svc.LogPath = cmds.LogPath
	}
	if cmds.InstallPath != "" {
		svc.InstallPath = cmds.InstallPath
	}
	if err := c.DB.Save(&svc).Error; err != nil {
		return model.Service{}, err
	}
	c.Audit("service.commands.rebuild", svc.Target, role, model.EnvProd, "成功", "从 "+svc.BundleID+" 重新提取启停命令")
	return svc, nil
}
