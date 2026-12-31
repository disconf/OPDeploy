package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"opdeploy/internal/core"
	"opdeploy/internal/probe"

	"github.com/gin-gonic/gin"
)

func (s *Server) getLLMConfig(g *gin.Context) {
	g.JSON(http.StatusOK, s.Core.LLMStatus())
}

func (s *Server) setLLMConfig(g *gin.Context) {
	var req core.LLMConfigRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.ConfigureLLM(req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) testLLM(g *gin.Context) {
	reply, err := s.Core.TestLLM(g.Request.Context())
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"ok": true, "reply": reply})
}

func (s *Server) listTemplates(g *gin.Context) {
	list, err := s.Core.ListTemplates()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) getTemplate(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.GetTemplate(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) createTemplate(g *gin.Context) {
	var req core.TemplateRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.CreateTemplate(req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) updateTemplate(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req core.TemplateRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.UpdateTemplate(uint(id), req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) deleteTemplate(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	confirm := g.Query("confirm") == "true"
	if err := s.Core.DeleteTemplate(uint(id), confirm, s.role(g)); err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"deleted": id})
}

func (s *Server) importStarterTemplate(g *gin.Context) {
	view, err := s.Core.ImportStarterTemplate(s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) listWorkspaces(g *gin.Context) {
	list, err := s.Core.ListWorkspaces()
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, list)
}

func (s *Server) getWorkspace(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	view, err := s.Core.GetWorkspace(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) createWorkspace(g *gin.Context) {
	var req core.WorkspaceRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.CreateWorkspace(req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) updateWorkspace(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req core.WorkspaceRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.UpdateWorkspace(uint(id), req, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) deleteWorkspace(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req struct {
		Confirm bool   `json:"confirm"`
		Reason  string `json:"reason"`
	}
	_ = g.ShouldBindJSON(&req)
	if !req.Confirm {
		req.Confirm = g.Query("confirm") == "true"
	}
	if err := s.Core.DeleteWorkspace(uint(id), req.Confirm, req.Reason, s.role(g)); err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, gin.H{"deleted": id})
}

// probeWorkspaceEnv 对目标机执行只读环境探测，结果缓存到工作区供 AI 生成/排障使用。
// 密码仅经内存环境变量注入探测进程，不落库、不进对话或产物。
func (s *Server) probeWorkspaceEnv(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	w, err := s.Core.GetWorkspace(uint(id))
	if err != nil {
		fail(g, err)
		return
	}
	var req struct {
		SSH *core.SSHCred `json:"ssh,omitempty"`
	}
	_ = g.ShouldBindJSON(&req)
	cred := probe.Cred{}
	if req.SSH != nil {
		cred = probe.Cred{
			Target: strings.TrimSpace(req.SSH.Target), Port: req.SSH.Port,
			User: req.SSH.User, Password: req.SSH.Password, PrivateKey: req.SSH.PrivateKey,
		}
	}
	if cred.Target == "" && len(w.Nodes) > 0 {
		cred.Target = w.Nodes[0].IP
	}
	snap, err := probe.Run(g.Request.Context(), w.Nodes, w.Service, s.Cfg.RepoBaseURL, cred)
	if err != nil {
		fail(g, err)
		return
	}
	if err := s.Core.SaveProbeSnapshot(uint(id), snap, s.role(g)); err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, snap)
}

func (s *Server) getWorkspaceEnv(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	snap := s.Core.EnvSnapshot(uint(id))
	if snap == nil {
		g.JSON(http.StatusOK, gin.H{"hosts": []any{}})
		return
	}
	g.JSON(http.StatusOK, snap)
}

func (s *Server) chatWorkspace(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req struct {
		Prompt       string `json:"prompt"`
		AllowCleanup bool   `json:"allow_cleanup"`
	}
	if err := g.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Prompt) == "" {
		fail(g, errors.New("对话内容不能为空"))
		return
	}
	res, err := s.Core.Chat(g.Request.Context(), uint(id), req.Prompt, s.role(g), s.env(g), req.AllowCleanup)
	if err != nil {
		// 仍返回对话提示与 llm_enabled，便于前端直接展示明确原因
		g.JSON(http.StatusOK, res)
		return
	}
	g.JSON(http.StatusOK, res)
}

func (s *Server) analyzeWorkspace(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req struct {
		Question string `json:"question"`
		TaskID   string `json:"task_id"`
	}
	_ = g.ShouldBindJSON(&req)
	res, err := s.Core.AnalyzeWorkspace(g.Request.Context(), uint(id), req.Question, req.TaskID)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, res)
}

func (s *Server) applyPatch(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req struct {
		Patches map[string]string `json:"patches"`
		Params  map[string]string `json:"params"`
	}
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.ApplyAnalysis(uint(id), req.Patches, req.Params, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

func (s *Server) saveWorkspaceAsTemplate(g *gin.Context) {
	id, _ := strconv.Atoi(g.Param("id"))
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	view, err := s.Core.SaveWorkspaceAsTemplate(uint(id), req.Name, req.Description, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}
