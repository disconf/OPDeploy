package core

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"

	"opdeploy/internal/llm"
	"opdeploy/internal/model"
)

// LLMConfigRequest 平台设置页在线配置大模型
type LLMConfigRequest struct {
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	Model     string `json:"model"`
	DiagModel string `json:"diag_model"`
	Mode      string `json:"mode"`
	ClearKey  bool   `json:"clear_key"`
}

// CurrentLLM 并发安全地获取当前生效的 LLM 客户端快照
func (c *Core) CurrentLLM() *llm.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.LLM
}

// syncLLM 数据库配置优先于 .env，保证界面配置重启后仍生效
func (c *Core) syncLLM() {
	var s model.LLMSetting
	if err := c.DB.Where("id = ?", 1).First(&s).Error; err != nil {
		return
	}
	c.LLM = llm.New(s.BaseURL, c.loadLLMKey(s.APIKey), s.Model, s.DiagModel, s.Mode)
}

func (c *Core) storeLLMKey(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	key, err := deriveKey(c.Cfg.VaultKey)
	if err != nil {
		return "", err
	}
	enc, err := encryptAESGCM(key, []byte(plain))
	if err != nil {
		return "", err
	}
	return "enc:" + hex.EncodeToString(enc), nil
}

func (c *Core) loadLLMKey(stored string) string {
	if stored == "" {
		return ""
	}
	if !strings.HasPrefix(stored, "enc:") {
		return "" // 不信任未加密历史值
	}
	key, err := deriveKey(c.Cfg.VaultKey)
	if err != nil {
		return ""
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(stored, "enc:"))
	if err != nil {
		return ""
	}
	plain, err := decryptAESGCM(key, raw)
	if err != nil {
		return ""
	}
	return string(plain)
}

// LLMStatus 返回脱敏后的当前配置（API Key 不回传明文）
func (c *Core) LLMStatus() model.LLMSetting {
	var s model.LLMSetting
	_ = c.DB.Where("id = ?", 1).First(&s).Error
	s.HasAPIKey = c.loadLLMKey(s.APIKey) != ""
	s.APIKey = ""
	if s.BaseURL == "" {
		s.BaseURL = c.Cfg.LLMBaseURL
	}
	if s.Model == "" {
		s.Model = c.Cfg.LLMModel
	}
	if s.DiagModel == "" {
		s.DiagModel = c.Cfg.LLMDiagModel
	}
	if s.Mode == "" {
		s.Mode = c.Cfg.LLMMode
	}
	client := c.CurrentLLM()
	s.HasAPIKey = s.HasAPIKey || client.APIKey != ""
	return s
}

// ConfigureLLM 保存界面配置并即时生效
func (c *Core) ConfigureLLM(req LLMConfigRequest, role string) (model.LLMSetting, error) {
	if role == model.RoleAuditor {
		return model.LLMSetting{}, errors.New("权限拦截：审计只读角色不可修改大模型配置")
	}
	var s model.LLMSetting
	_ = c.DB.Where("id = ?", 1).First(&s).Error
	s.ID = 1
	s.BaseURL = strings.TrimSpace(req.BaseURL)
	s.Model = strings.TrimSpace(req.Model)
	if s.Model == "" {
		s.Model = "deepseek-chat"
	}
	s.DiagModel = strings.TrimSpace(req.DiagModel)
	s.Mode = req.Mode
	if s.Mode != "routing" {
		s.Mode = "single"
	}
	plainKey := ""
	if req.ClearKey {
		s.APIKey = ""
	} else if strings.TrimSpace(req.APIKey) != "" {
		plainKey = strings.TrimSpace(req.APIKey)
		enc, err := c.storeLLMKey(plainKey)
		if err != nil {
			return model.LLMSetting{}, err
		}
		s.APIKey = enc
	} else {
		plainKey = c.loadLLMKey(s.APIKey)
	}
	if err := c.DB.Save(&s).Error; err != nil {
		return model.LLMSetting{}, err
	}
	c.mu.Lock()
	c.LLM = llm.New(s.BaseURL, plainKey, s.Model, s.DiagModel, s.Mode)
	c.mu.Unlock()
	c.Audit("llm.configure", s.BaseURL, role, "", "已生效", "model="+s.Model+" mode="+s.Mode)
	return c.LLMStatus(), nil
}

// TestLLM 使用当前配置做一次真实连通性探测
func (c *Core) TestLLM(ctx context.Context) (string, error) {
	client := c.CurrentLLM()
	if !client.Enabled() {
		return "", errors.New("大模型未配置：请先填写 Base URL 与模型")
	}
	reply, err := client.Complete(ctx, "generate", "只回复 OK 两个字母", "ping")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(reply), nil
}

