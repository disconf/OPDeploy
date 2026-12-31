package api

import (
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"

	"opdeploy/internal/ansible"
	"opdeploy/internal/config"
	"opdeploy/internal/core"
	"opdeploy/internal/model"

	"github.com/gin-gonic/gin"
)

type Server struct {
	Core *core.Core
	Cfg  config.Config
}

func NewRouter(c *core.Core, cfg config.Config) *gin.Engine {
	s := &Server{Core: c, Cfg: cfg}
	r := gin.New()
	r.Use(gin.Recovery(), s.cors(), s.auth())
	v1 := r.Group("/api/v1")
	{
		v1.GET("/health", func(g *gin.Context) {
			g.JSON(http.StatusOK, gin.H{"status": "ok", "db": s.Cfg.DBDriver, "llm": s.Core.CurrentLLM().Enabled(), "version": "v4.1-CUSTOM"})
		})
		v1.GET("/llm/config", s.getLLMConfig)
		v1.POST("/llm/config", s.setLLMConfig)
		v1.POST("/llm/test", s.testLLM)
		v1.GET("/templates", s.listTemplates)
		v1.POST("/templates", s.createTemplate)
		v1.POST("/templates/import-starter", s.importStarterTemplate)
		v1.GET("/templates/:id", s.getTemplate)
		v1.PUT("/templates/:id", s.updateTemplate)
		v1.DELETE("/templates/:id", s.deleteTemplate)
		v1.GET("/workspaces", s.listWorkspaces)
		v1.POST("/workspaces", s.createWorkspace)
		v1.GET("/workspaces/:id", s.getWorkspace)
		v1.PUT("/workspaces/:id", s.updateWorkspace)
		v1.DELETE("/workspaces/:id", s.deleteWorkspace)
		v1.GET("/workspaces/:id/env", s.getWorkspaceEnv)
		v1.POST("/workspaces/:id/probe", s.probeWorkspaceEnv)
		v1.POST("/workspaces/:id/chat", s.chatWorkspace)
		v1.POST("/workspaces/:id/analyze", s.analyzeWorkspace)
		v1.POST("/workspaces/:id/apply-patch", s.applyPatch)
		v1.POST("/workspaces/:id/save-as-template", s.saveWorkspaceAsTemplate)
		v1.POST("/plan", s.createPlan)
		v1.GET("/plan/:id", s.getPlan)
		v1.POST("/plan/:id/update", s.updatePlan)
		v1.POST("/plan/:id/review", s.reviewPlan)
		v1.POST("/plan/:id/dryrun", s.dryRun)
		v1.POST("/deploy", s.deploy)
		v1.POST("/deploy/async", s.deployAsync)
		v1.GET("/tasks", s.listTasks)
		v1.GET("/tasks/:id/logs", s.taskLogs)
		v1.POST("/tasks/:id/cancel", s.cancelTask)
		v1.POST("/diagnose", s.diagnose)
		v1.GET("/services", s.listServices)
		v1.POST("/services/import", s.importService)
		v1.GET("/services/:id", s.getService)
		v1.POST("/services/:id/config/push", s.pushConfig)
		v1.POST("/services/:id/config/reload", s.reloadService)
		v1.POST("/services/:id/action", s.serviceAction)
		v1.POST("/services/:id/commands", s.updateServiceCommands)
		v1.POST("/services/:id/commands/rebuild", s.rebuildServiceCommands)
		v1.GET("/bundles", s.listBundles)
		v1.GET("/bundles/:id", s.getBundle)
		v1.GET("/repo", s.listRepo)
		v1.GET("/repo/facts", s.repoFacts)
		v1.GET("/repo/readiness", s.repoReadiness)
		v1.POST("/repo/upload", s.uploadPackage)
		v1.POST("/repo/fetch", s.fetchPackage)
		v1.POST("/repo/import", s.importArtifact)
		v1.GET("/registry", s.listRegistry)
		v1.POST("/registry/sync", s.syncRegistry)
		v1.GET("/certs", s.listCerts)
		v1.POST("/certs/upload", s.uploadCert)
		v1.POST("/certs/bind", s.bindCert)
		v1.GET("/hosts", s.listHosts)
		v1.POST("/hosts/import", s.importHosts)
		v1.GET("/audit", s.listAudit)
		v1.GET("/mcp/tools", s.mcpTools)
		v1.POST("/semaphore/jobs", s.semaphoreJobs)
	}
	return r
}

func (s *Server) cors() gin.HandlerFunc {
	return func(g *gin.Context) {
		g.Header("Access-Control-Allow-Origin", s.Cfg.CORSOrigin)
		g.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-OPDeploy-Role, X-OPDeploy-Env")
		g.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		if g.Request.Method == http.MethodOptions {
			g.AbortWithStatus(http.StatusNoContent)
			return
		}
		g.Next()
	}
}

func (s *Server) auth() gin.HandlerFunc {
	return func(g *gin.Context) {
		if s.Cfg.AuthToken != "" && g.GetHeader("Authorization") != "Bearer "+s.Cfg.AuthToken {
			g.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "未授权：缺少有效 OPDEPLOY_TOKEN"})
			return
		}
		g.Next()
	}
}

func fail(g *gin.Context, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, ansible.ErrRuntimeMissing) {
		status = http.StatusServiceUnavailable
	}
	if strings.Contains(err.Error(), "未找到") || strings.Contains(err.Error(), "record not found") {
		status = http.StatusNotFound
	}
	g.JSON(status, gin.H{"error": err.Error()})
}

func (s *Server) role(g *gin.Context) string {
	r := g.GetHeader("X-OPDeploy-Role")
	if r == "" {
		r = model.RoleEngineer
	}
	return r
}
func (s *Server) env(g *gin.Context) string {
	e := g.GetHeader("X-OPDeploy-Env")
	if e == "" {
		e = model.EnvStaging
	}
	return e
}

func (s *Server) createPlan(g *gin.Context) {
	var req struct {
		Prompt       string `json:"prompt"`
		WorkspaceID  uint   `json:"workspace_id"`
		AllowCleanup bool   `json:"allow_cleanup"`
	}
	if err := g.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Prompt) == "" {
		fail(g, errors.New("prompt 不能为空"))
		return
	}
	view, err := s.Core.CreatePlan(g.Request.Context(), req.Prompt, s.env(g), s.role(g), req.WorkspaceID, req.AllowCleanup)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) getPlan(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.PlanView(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) updatePlan(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req core.UpdatePlanRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.UpdatePlan(uint(id), req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) reviewPlan(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.Review(uint(id), s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) dryRun(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.DryRun(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) deploy(g *gin.Context) {
	var req core.DeployRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	if req.Role == "" {
		req.Role = s.role(g)
	}
	if req.Env == "" {
		req.Env = s.env(g)
	}
	view, err := s.Core.Deploy(g.Request.Context(), req)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

// deployAsync 立即返回 202 + task_id，后台协程执行 Ansible。
// 前端轮询 /tasks/:id/logs，HTTP 连接断开不再影响远程任务。
func (s *Server) deployAsync(g *gin.Context) {
	var req core.DeployRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	if req.Role == "" {
		req.Role = s.role(g)
	}
	if req.Env == "" {
		req.Env = s.env(g)
	}
	taskID, err := s.Core.StartDeploy(req)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusAccepted, gin.H{
		"task_id": taskID, "status": model.StageRunning,
		"poll_url": "/api/v1/tasks/" + taskID + "/logs",
		"note":     "部署已在平台后台独立上下文执行，关闭页面或网络断开不会中断远程任务",
	})
}

func (s *Server) cancelTask(g *gin.Context) {
	if err := s.Core.CancelTask(g.Param("id")); err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"task_id": g.Param("id"), "cancelled": true})
}

func (s *Server) listTasks(g *gin.Context) {
	list, err := s.Core.ListTasks()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) taskLogs(g *gin.Context) {
	view, err := s.Core.TaskDetail(g.Param("id"))
	if err != nil {
		fail(g, err)
		return
	}
	if g.Query("stream") == "1" {
		g.Header("Content-Type", "text/event-stream")
		g.Header("Cache-Control", "no-cache")
		g.Writer.WriteHeader(http.StatusOK)
		for _, line := range view.Logs {
			_, _ = fmt.Fprintf(g.Writer, "data: %s\n\n", line)
		}
		_, _ = fmt.Fprintf(g.Writer, "event: done\ndata: %s\n\n", view.Status)
		g.Writer.Flush()
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) diagnose(g *gin.Context) {
	var req struct {
		ErrorText string `json:"error_text"`
		Service   string `json:"service"`
	}
	_ = g.ShouldBindJSON(&req)
	g.JSON(http.StatusOK, gin.H{"diagnosis": ansible.Diagnose(req.ErrorText, req.Service)})
}

func (s *Server) listServices(g *gin.Context) {
	list, err := s.Core.ListServices()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) getService(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.ServiceDetail(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) pushConfig(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	svc, err := s.Core.ServiceDetail(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	var req struct {
		ConfigText string `json:"config_text"`
	}
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	diff, err := s.Core.PushConfig(svc.InstanceID, req.ConfigText, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"diff": diff, "instance_id": svc.InstanceID})
}

func (s *Server) reloadService(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	svc, err := s.Core.ServiceDetail(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{
		"instance_id": svc.InstanceID, "status": svc.Status,
		"config_ver": svc.ConfigVer, "action": "reload + 探针校验由 Ansible 下发任务完成",
	})
}

// importService 把产物工作区已实施成功的产物登记到应用服务列表（小 CMDB）。
func (s *Server) importService(g *gin.Context) {
	var req core.ImportServiceRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	svc, err := s.Core.ImportServiceFromWorkspace(req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, svc)
}

func (s *Server) serviceAction(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req core.ServiceActionRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	res, err := s.Core.ServiceAction(uint(id), req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	if res.ExitCode != 0 {
		g.JSON(http.StatusOK, gin.H{"result": res, "warning": "命令执行失败，详见 output/logs"})
		return
	}
	g.JSON(http.StatusOK, res)
}

func (s *Server) updateServiceCommands(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req core.ServiceCommandsRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	svc, err := s.Core.UpdateServiceCommands(uint(id), req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, svc)
}

func (s *Server) rebuildServiceCommands(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	svc, err := s.Core.RebuildServiceCommands(uint(id), s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, svc)
}

func (s *Server) listBundles(g *gin.Context) {
	list, err := s.Core.ListBundles()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) getBundle(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.BundleDetail(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) listRepo(g *gin.Context) {
	list, err := s.Core.ListArtifactViews()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

// repoFacts 返回注入 AI 的权威仓库事实（真实地址 + 制品清单），便于前端展示与验收。
func (s *Server) repoFacts(g *gin.Context) {
	g.JSON(http.StatusOK, s.Core.RepoFacts())
}

func (s *Server) repoReadiness(g *gin.Context) {
	state, cmd := s.Core.Readiness(g.Query("name"), g.Query("version"), g.Query("arch"))
	g.JSON(http.StatusOK, gin.H{"state": state, "suggestion": cmd})
}

func (s *Server) importArtifact(g *gin.Context) {
	var req core.ImportArtifactRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	if req.Role == "" {
		req.Role = s.role(g)
	}
	a, cmd, err := s.Core.ImportArtifact(req)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"artifact": a, "download_cmd": cmd})
}

func (s *Server) listRegistry(g *gin.Context) {
	list, err := s.Core.ListArtifacts()
	if err != nil {
		fail(g, err)
		return
	}
	images := []model.Artifact{}
	for _, a := range list {
		if a.Kind == "image" {
			images = append(images, a)
		}
	}
	g.JSON(http.StatusOK, gin.H{"registry_url": s.Cfg.RegistryURL, "images": images})
}

func (s *Server) syncRegistry(g *gin.Context) {
	bin, err := exec.LookPath("skopeo")
	if err != nil {
		fail(g, errors.New("未检测到 skopeo：镜像公网回灌须在 Linux / WSL2 控制端执行 skopeo copy --all"))
		return
	}
	var req struct {
		Source string `json:"source"`
		Target string `json:"target"`
	}
	if err := g.ShouldBindJSON(&req); err != nil || !strings.HasPrefix(req.Source, "docker://") || !strings.HasPrefix(req.Target, "docker://") {
		fail(g, errors.New("source 与 target 必须以 docker:// 开头"))
		return
	}
	cmd := exec.CommandContext(g.Request.Context(), bin, "copy", "--all", req.Source, req.Target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		fail(g, fmt.Errorf("skopeo copy 失败: %s", string(out)))
		return
	}
	g.JSON(http.StatusOK, gin.H{"ok": true, "command": "skopeo copy --all " + req.Source + " " + req.Target})
}

func (s *Server) listCerts(g *gin.Context) {
	list, err := s.Core.ListCerts()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) uploadCert(g *gin.Context) {
	var req core.CertRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	req.Mode = "managed"
	if req.Role == "" {
		req.Role = s.role(g)
	}
	c, err := s.Core.UpsertCert(req)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, c)
}

func (s *Server) bindCert(g *gin.Context) {
	var req core.CertRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	req.Mode = "external"
	if req.Role == "" {
		req.Role = s.role(g)
	}
	c, err := s.Core.UpsertCert(req)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, c)
}

func (s *Server) listHosts(g *gin.Context) {
	list, err := s.Core.ListHosts()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) importHosts(g *gin.Context) {
	var items []core.HostRequest
	if err := g.ShouldBindJSON(&items); err != nil {
		fail(g, err)
		return
	}
	if len(items) > 0 && items[0].Role == "" {
		for i := range items {
			items[i].Role = s.role(g)
		}
	}
	n, err := s.Core.ImportHosts(items)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"added": n, "total": len(items)})
}

func (s *Server) listAudit(g *gin.Context) {
	list, err := s.Core.ListAudit()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) mcpTools(g *gin.Context) {
	g.JSON(http.StatusOK, gin.H{"server": "opdeploy", "transport": "streamable-http", "tools": s.Core.MCPServerTools()})
}

func (s *Server) semaphoreJobs(g *gin.Context) {
	g.JSON(http.StatusNotImplemented, gin.H{"error": "Semaphore REST API 适配为 V0.3+ 能力；V0.1 由内置 Go Ansible Runner 直跑"})
}

