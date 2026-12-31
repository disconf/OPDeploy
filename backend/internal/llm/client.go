package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Client 兼容 OpenAI /v1/chat/completions 的LLM适配层：
// DeepSeek、Ollama、vLLM、本地模型均可直接接入。
type Client struct {
	BaseURL   string
	APIKey    string
	Model     string
	DiagModel string
	Mode      string // single | routing
	HTTP      *http.Client
}

// TimeoutFromEnv 生成/分析这类长任务的 HTTP 超时。
// 完整 playbook 文件集输出耗时长，默认 300s（旧版写死 180s，实测生成 176s 贴边易被截断）。
func TimeoutFromEnv() time.Duration {
	sec := envInt("OPDEPLOY_LLM_TIMEOUT_SEC", 300)
	if sec < 30 {
		sec = 30
	}
	if sec > 3600 {
		sec = 3600
	}
	return time.Duration(sec) * time.Second
}

// MaxTokensFromEnv 可选的最大输出 token 数；0 表示不下发该字段（由服务端默认决定）。
func MaxTokensFromEnv() int { return envInt("OPDEPLOY_LLM_MAX_TOKENS", 0) }

// RetriesFromEnv 可重试失败（空/截断响应、网络中断、5xx/429）的额外尝试次数。
func RetriesFromEnv() int {
	n := envInt("OPDEPLOY_LLM_RETRIES", 2)
	if n < 0 {
		n = 0
	}
	if n > 5 {
		n = 5
	}
	return n
}

// JSONModeFromEnv 是否下发 response_format=json_object（仅 OpenAI 兼容且支持该字段的服务可开）。
func JSONModeFromEnv() bool { return os.Getenv("OPDEPLOY_LLM_JSON_MODE") == "1" }

func envInt(name string, def int) int {
	s := strings.TrimSpace(os.Getenv(name))
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

func New(baseURL, apiKey, model, diagModel, mode string) *Client {
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		APIKey:    apiKey,
		Model:     model,
		DiagModel: diagModel,
		Mode:      mode,
		HTTP:      &http.Client{Timeout: TimeoutFromEnv()},
	}
}

func (c *Client) Enabled() bool { return c.BaseURL != "" }

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type request struct {
	Model          string            `json:"model"`
	Messages       []message         `json:"messages"`
	Temperature    float64           `json:"temperature"`
	MaxTokens      int               `json:"max_tokens,omitempty"`
	ResponseFormat map[string]string `json:"response_format,omitempty"`
}

type response struct {
	Choices []struct {
		Message      message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// ErrTransient 标记可安全重试的大模型调用失败（生成/分析均为幂等只读调用）。
var ErrTransient = errors.New("LLM 临时性失败")

// Complete 按场景选择模型；routing 模式下诊断优先使用本地模型（敏感日志不出本机）。
// 对空响应、半截 JSON、网络中断、5xx/429 做有限次退避重试；长时间耗尽的失败不再重试，
// 避免长生成任务重复等待数分钟。
func (c *Client) Complete(ctx context.Context, scenario, system, user string) (string, error) {
	if !c.Enabled() {
		return "", fmt.Errorf("LLM 未配置")
	}
	model := c.Model
	if c.Mode == "routing" && scenario == "diagnose" && c.DiagModel != "" {
		model = c.DiagModel
	}
	body, _ := json.Marshal(request{
		Model: model,
		Messages: []message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature:    0.1,
		MaxTokens:      MaxTokensFromEnv(),
		ResponseFormat: jsonMode(),
	})
	endpoint := c.BaseURL
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/v1/chat/completions"
	}

	// 单次构建请求体可复用；重试时重新 NewRequestWithContext 以重置 body。
	attempts := RetriesFromEnv() + 1
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		start := time.Now()
		content, err := c.once(ctx, endpoint, body)
		if err == nil {
			return content, nil
		}
		lastErr = err
		elapsed := time.Since(start)
		// 长任务耗尽后重试通常同样失败且代价极高，直接给出明确诊断。
		if elapsed > 60*time.Second || !errors.Is(err, ErrTransient) || attempt == attempts {
			break
		}
		wait := time.Duration(attempt) * time.Second
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("LLM 调用被取消（已尝试 %d 次）: %w；上一次: %v", attempt, ctx.Err(), err)
		case <-time.After(wait):
		}
	}
	return "", lastErr
}

func jsonMode() map[string]string {
	if JSONModeFromEnv() {
		return map[string]string{"type": "json_object"}
	}
	return nil
}

func (c *Client) once(ctx context.Context, endpoint string, body []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: LLM 请求失败（连接中断/超时）: %v；建议检查网络或调大 OPDEPLOY_LLM_TIMEOUT_SEC", ErrTransient, err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if readErr != nil {
		return "", fmt.Errorf("%w: LLM 响应读取中断（已收 %d 字节）: %v", ErrTransient, len(raw), readErr)
	}
	if resp.StatusCode >= 400 {
		msg := fmt.Sprintf("LLM HTTP %d: %s", resp.StatusCode, truncateDiag(string(raw)))
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			return "", fmt.Errorf("%w: %s", ErrTransient, msg)
		}
		return "", errors.New(msg)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", fmt.Errorf("%w: LLM 返回空响应体（HTTP %d，0 字节）；常见于网关/代理在长生成请求中提前断连，可调大 OPDEPLOY_LLM_TIMEOUT_SEC 或换更快模型",
			ErrTransient, resp.StatusCode)
	}
	var out response
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("%w: LLM 响应截断或不是合法 JSON（HTTP %d，%d 字节）: %v；开头片段: %s",
			ErrTransient, resp.StatusCode, len(raw), err, truncateDiag(string(raw)))
	}
	if out.Error != nil {
		return "", fmt.Errorf("LLM 错误: %s", out.Error.Message)
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("%w: LLM 返回空 choices（HTTP %d，%d 字节）", ErrTransient, resp.StatusCode, len(raw))
	}
	content := out.Choices[0].Message.Content
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("%w: LLM 返回空 content（finish_reason=%s）；可能触发输出长度上限，可配置 OPDEPLOY_LLM_MAX_TOKENS",
			ErrTransient, out.Choices[0].FinishReason)
	}
	return content, nil
}

func truncateDiag(s string) string {
	r := []rune(s)
	if len(r) > 300 {
		return string(r[:300]) + "...[已截断]"
	}
	return s
}

// ExtractJSON 从模型输出中稳健提取首个 JSON 对象，容忍 markdown 代码块包裹。
func ExtractJSON(s string) (map[string]any, error) {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("输出中未找到 JSON 对象")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s[start:end+1]), &m); err != nil {
		return nil, err
	}
	return m, nil
}
