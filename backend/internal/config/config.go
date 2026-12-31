package config

import (
	"net/url"
	"os"
	"strings"
)

// Config 冻结 V0.1 运行口径：DSN 为空时用本地 SQLite 降级，
// 生产/团队部署由 Compose 注入 MySQL 8 DSN。
type Config struct {
	Port         string
	DBDriver     string // mysql | sqlite
	DatabaseDSN  string
	LLMMode      string // single | routing
	LLMBaseURL   string // OpenAI 兼容端点：DeepSeek / Ollama / vLLM
	LLMAPIKey    string
	LLMModel     string // 生成 YAML/剧本
	LLMDiagModel string // 按场景路由时的诊断模型（本地模型优先）
	RepoRoot     string
	RepoBaseURL  string // 目标机可访问的软件仓库 HTTP 根地址
	CertRoot     string
	RegistryURL  string
	SemaphoreURL string
	VaultKey     string
	AuthToken    string
	CORSOrigin   string
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func Load() Config {
	c := Config{
		Port:         env("PORT", "8080"),
		DBDriver:     env("DB_DRIVER", "sqlite"),
		DatabaseDSN:  os.Getenv("DATABASE_DSN"),
		LLMMode:      env("LLM_MODE", "single"),
		LLMBaseURL:   os.Getenv("LLM_BASE_URL"),
		LLMAPIKey:    os.Getenv("LLM_API_KEY"),
		LLMModel:     env("LLM_MODEL", "deepseek-chat"),
		LLMDiagModel: env("LLM_DIAG_MODEL", ""),
		RepoRoot:     env("REPO_ROOT", "./data/repo"),
		RepoBaseURL:  env("REPO_BASE_URL", "http://127.0.0.1:8081"),
		CertRoot:     env("CERT_ROOT", "./data/certs"),
		RegistryURL:  env("REGISTRY_URL", ""),
		SemaphoreURL: os.Getenv("SEMAPHORE_URL"),
		VaultKey:     os.Getenv("VAULT_MASTER_KEY"),
		AuthToken:    os.Getenv("OPDEPLOY_TOKEN"),
		CORSOrigin:   env("CORS_ORIGIN", "*"),
	}
	// 仅当未显式指定 DB_DRIVER 且 DSN 为 MySQL 格式时自动切换，避免覆盖 sqlite 降级配置
	if os.Getenv("DB_DRIVER") == "" && strings.Contains(c.DatabaseDSN, "@tcp(") {
		c.DBDriver = "mysql"
	}
	c.RepoBaseURL = resolveRepoBaseURL(c.RepoBaseURL)
	return c
}

// resolveRepoBaseURL 保证注入 AI 的仓库地址是目标机可访问的真实地址，不是环回占位。
// 优先级：OPDEPLOY_REPO_URL 显式覆盖 > REPO_BASE_URL > 环回时用 OPDEPLOY_PUBLIC_HOST 推导。
func resolveRepoBaseURL(v string) string {
	if u := strings.TrimRight(strings.TrimSpace(os.Getenv("OPDEPLOY_REPO_URL")), "/"); u != "" {
		return u
	}
	v = strings.TrimRight(strings.TrimSpace(v), "/")
	if v == "" {
		return v
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" {
		return v
	}
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "localhost", "::1", "0.0.0.0":
		if host := strings.TrimSpace(os.Getenv("OPDEPLOY_PUBLIC_HOST")); host != "" {
			port := u.Port()
			if port == "" {
				port = "8081"
			}
			return u.Scheme + "://" + host + ":" + port + u.Path
		}
	}
	return v
}
