package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"

	"opdeploy/internal/agent"
	"opdeploy/internal/model"
	"opdeploy/internal/probe"
)

// ImportServiceRequest 把「产物工作区里已实施成功」的产物登记为应用服务档案（小 CMDB）。
// 只登记档案与生成部署包，不执行任何部署、启停或清理动作，也不触碰目标机。
type ImportServiceRequest struct {
	WorkspaceID uint   `json:"workspace_id"`
	Target      string `json:"target"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Mode        string `json:"mode"`
	Arch        string `json:"arch"`
	OS          string `json:"os"`
	Ports       string `json:"ports"`
	Status      string `json:"status"`
	TaskID      string `json:"task_id"`
}

// ImportServiceFromWorkspace 从工作区最新一份产物提取服务档案与启停命令。
// 数据来源优先级：请求显式值 > 最新 plan 槽位 > 工作区参数/环境快照/关联任务；不做任何猜测性远程操作。
func (c *Core) ImportServiceFromWorkspace(req ImportServiceRequest, role string) (model.Service, error) {
	if role == model.RoleAuditor {
		return model.Service{}, errors.New("权限拦截：审计只读角色不可导入服务档案")
	}
	if req.WorkspaceID == 0 {
		return model.Service{}, errors.New("请选择产物工作区")
	}
	var w model.Workspace
	if err := c.DB.First(&w, req.WorkspaceID).Error; err != nil {
		return model.Service{}, fmt.Errorf("产物工作区不存在: %w", err)
	}
	if w.LatestPlanID == 0 {
		return model.Service{}, errors.New("该工作区尚无产物，请先在对话实施台生成产物再导入")
	}
	p, err := c.getPlan(w.LatestPlanID)
	if err != nil || p.WorkspaceID != w.ID {
		return model.Service{}, errors.New("未找到该工作区的最新产物，请重新生成后再导入")
	}
	files := c.planFiles(p)
	delete(files, "inventory") // 部署包内不含任何凭据/主机清单
	if len(files) == 0 {
		return model.Service{}, errors.New("最新产物为空（DRAFT 追问态），请生成完整产物后再导入")
	}

	s := c.planSlots(p)
	params := map[string]string{}
	_ = json.Unmarshal([]byte(w.ParamsJSON), &params)
	var snap probe.EnvSnapshot
	if w.EnvJSON != "" {
		_ = json.Unmarshal([]byte(w.EnvJSON), &snap)
	}
	var host probe.HostEnv
	if len(snap.Hosts) > 0 {
		host = snap.Hosts[0]
	}

	name := firstNonEmpty(req.Name, s.Service, w.Service, params["nginx_service_name"])
	version := firstNonEmpty(req.Version, s.Version, params["nginx_version"])
	target := firstNonEmpty(req.Target, s.Target, c.planTaskTarget(p.TaskID), host.IP, ipInParams(params))
	if name == "" || version == "" {
		return model.Service{}, errors.New("无法从产物识别服务名称/版本，请在导入窗口手工填写")
	}
	if net.ParseIP(strings.TrimSpace(target)) == nil {
		return model.Service{}, errors.New("请填写目标服务器 IP（IPv4），导入需要明确服务部署在哪台机器")
	}
	arch := firstNonEmpty(req.Arch, s.Arch, host.Arch, "x86_64")
	// OS 以工作区环境快照为准（如 "CentOS Linux 7 (Core)"），槽位里的 "Linux" 太泛
	osName := firstNonEmpty(req.OS, host.OS, s.OS, "CentOS 7/8/Stream 9 · Ubuntu 20.04/22.04")
	mode := firstNonEmpty(req.Mode, s.Mode, "custom")
	ports := firstNonEmpty(req.Ports, joinPorts(s.Ports), params["nginx_listen_port"], "80")
	status := firstNonEmpty(req.Status, "待核验")
	taskID := firstNonEmpty(req.TaskID, p.TaskID)

	paths := inferPaths(files)
	cmds := inferServiceCommands(files, name)
	inst := fmt.Sprintf("%s-%s-%s", name, version, target)
	svc := model.Service{
		InstanceID: inst, Name: name, Version: version, Target: target,
		Mode: mode, Arch: arch, OS: osName,
		InstallPath: paths.Install, ConfigPath: paths.Config, LogPath: paths.Log,
		Ports: ports, Status: status, ConfigVer: 1, ConfigText: paths.MainConfig,
		StartCmd: cmds.StartCmd, StopCmd: cmds.StopCmd,
		RestartCmd: cmds.RestartCmd, StatusCmd: cmds.StatusCmd,
		ConfigFiles: cmds.ConfigFiles, TaskID: taskID, WorkspaceID: w.ID,
	}
	if cmds.InstallPath != "" {
		svc.InstallPath = cmds.InstallPath
	}
	if cmds.ConfigPath != "" {
		svc.ConfigPath = cmds.ConfigPath
	}
	if cmds.LogPath != "" {
		svc.LogPath = cmds.LogPath
	}
	// 重复导入同一实例：更新档案；新产物未提取到的字段才沿用手工修正值
	var existing model.Service
	if err := c.DB.Where("instance_id = ?", inst).First(&existing).Error; err == nil {
		svc.ID = existing.ID
		svc.ConfigVer = existing.ConfigVer
		svc.Status = firstNonEmpty(existing.Status, status)
		svc.ConfigText = firstNonEmpty(svc.ConfigText, existing.ConfigText)
		svc.StartCmd = pickNonEmpty(svc.StartCmd, existing.StartCmd)
		svc.StopCmd = pickNonEmpty(svc.StopCmd, existing.StopCmd)
		svc.RestartCmd = pickNonEmpty(svc.RestartCmd, existing.RestartCmd)
		svc.StatusCmd = pickNonEmpty(svc.StatusCmd, existing.StatusCmd)
		svc.ConfigFiles = pickNonEmpty(svc.ConfigFiles, existing.ConfigFiles)
	}
	if err := c.DB.Save(&svc).Error; err != nil {
		return model.Service{}, err
	}

	// 同步生成部署包，保证「从部署包重新提取」「基于此包新建部署」可用
	slots := agent.Slots{Service: name, Version: version, Mode: mode, Arch: arch, OS: osName}
	bundle, err := c.upsertBundle(slots, files, taskID, arch, osName, fmt.Sprintf("import=workspace:%d", w.ID))
	if err != nil {
		return svc, err
	}
	svc.BundleID = bundle.BundleID
	if err := c.DB.Save(&svc).Error; err != nil {
		return svc, err
	}
	c.Audit("service.import", svc.Target, role, model.EnvProd, "成功",
		fmt.Sprintf("从产物工作区 %s 手工登记 %s（未经平台部署探针校验，需点「状态」核验）；部署包 %s", w.Name, inst, bundle.BundleID))
	return svc, nil
}

// upsertBundle 打包产物并写入应用部署包表；自动入库与手工导入共用。
func (c *Core) upsertBundle(s agent.Slots, files map[string]string, taskID, arch, osName, note string) (model.Bundle, error) {
	fb, _ := json.Marshal(files)
	sum := sha256.Sum256(fb)
	bundleID := fmt.Sprintf("BDL-%s-%s-%s", s.Service, s.Version, arch)
	manifest := fmt.Sprintf("service=%s\nversion=%s\narch=%s\nos=%s\nmode=%s\nsha256=%s\ntask_id=%s\n",
		s.Service, s.Version, arch, osName, s.Mode, hex.EncodeToString(sum[:]), taskID)
	if note != "" {
		manifest += note + "\n"
	}
	bundle := model.Bundle{
		BundleID: bundleID, Name: s.Service, Version: s.Version, Mode: s.Mode,
		AdaptInfo: fmt.Sprintf("适配 %s · %s · %s", osName, arch, s.Version),
		FilesJSON: string(fb), Manifest: manifest, SHA256: hex.EncodeToString(sum[:]), TaskID: taskID,
	}
	if err := c.DB.Where("bundle_id = ?", bundleID).Assign(bundle).FirstOrCreate(&bundle).Error; err != nil {
		return model.Bundle{}, err
	}
	return bundle, nil
}

func (c *Core) planTaskTarget(taskID string) string {
	if taskID == "" {
		return ""
	}
	var t model.Task
	if err := c.DB.Where("task_id = ?", taskID).First(&t).Error; err != nil {
		return ""
	}
	return t.Target
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func joinPorts(ports []int) string {
	if len(ports) == 0 {
		return ""
	}
	out := make([]string, 0, len(ports))
	for _, p := range ports {
		if p <= 0 || p > 65535 { // AI 槽位偶尔给出 0，不能写进 CMDB 端口字段
			continue
		}
		out = append(out, fmt.Sprintf("%d", p))
	}
	return strings.Join(out, ",")
}

func ipInParams(params map[string]string) string {
	for _, v := range params {
		if net.ParseIP(strings.TrimSpace(v)) != nil {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
