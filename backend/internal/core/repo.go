package core

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"opdeploy/internal/model"
)

// Catalog 软件仓库 catalog.json（与 MySQL artifacts 表双向同步）
type Catalog struct {
	Artifacts []model.Artifact `json:"artifacts"`
}

func (c *Core) catalogPath() string { return filepath.Join(c.Cfg.RepoRoot, "catalog.json") }

func (c *Core) LoadCatalog() (Catalog, error) {
	cat := Catalog{}
	b, err := os.ReadFile(c.catalogPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			var list []model.Artifact
			if err := c.DB.Order("id asc").Find(&list).Error; err != nil {
				return cat, err
			}
			cat.Artifacts = list
			return cat, nil
		}
		return cat, err
	}
	if err := json.Unmarshal(b, &cat); err != nil {
		return cat, err
	}
	return cat, nil
}

func (c *Core) syncCatalog() error {
	cat, err := c.LoadCatalog()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.Cfg.RepoRoot, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(cat, "", "  ")
	if err := os.WriteFile(c.catalogPath(), b, 0o644); err != nil {
		return err
	}
	for _, a := range cat.Artifacts {
		if a.ID == 0 {
			var exist model.Artifact
			if err := c.DB.Where("name = ? AND version = ? AND arch = ? AND kind = ?", a.Name, a.Version, a.Arch, a.Kind).First(&exist).Error; err != nil {
				_ = c.DB.Create(&a).Error
			}
		}
	}
	return nil
}

type ImportArtifactRequest struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Arch       string `json:"arch"`
	OS         string `json:"os"`
	Kind       string `json:"kind"` // pkg | image | chart | bundle
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Source     string `json:"source"` // upload | public_backfill
	Role       string `json:"role"`
}

// ImportArtifact FR-12：sha256 校验后入 catalog，禁止覆盖已有条目
func (c *Core) ImportArtifact(req ImportArtifactRequest) (model.Artifact, string, error) {
	if req.Role == model.RoleAuditor {
		return model.Artifact{}, "", errors.New("权限拦截：审计只读角色不可导入制品")
	}
	if req.Name == "" || req.Version == "" || req.Arch == "" || req.Kind == "" {
		return model.Artifact{}, "", errors.New("name/version/arch/kind 为必填")
	}
	if strings.EqualFold(req.Version, "latest") {
		return model.Artifact{}, "", errors.New("禁止导入 latest 浮动版本")
	}
	if len(req.SHA256) != 64 {
		if _, err := hex.DecodeString(req.SHA256); err != nil || len(req.SHA256) != 64 {
			return model.Artifact{}, "", errors.New("sha256 必须为 64 位十六进制字符串")
		}
	}
	if !strings.HasPrefix(req.Source, "https://") && req.Source != "upload" && req.Source != "public_backfill" {
		return model.Artifact{}, "", errors.New("公网来源必须使用 https:// 或标记为 public_backfill/upload")
	}
	var exist model.Artifact
	err := c.DB.Where("name = ? AND version = ? AND arch = ? AND kind = ?", req.Name, req.Version, req.Arch, req.Kind).First(&exist).Error
	if err == nil {
		return exist, c.downloadCmd(exist), errors.New("制品已存在，禁止覆盖；如需更新请提升版本号")
	}
	a := model.Artifact{
		Name: req.Name, Version: req.Version, Arch: req.Arch, OS: req.OS,
		Kind: req.Kind, Path: req.Path, SHA256: strings.ToLower(req.SHA256),
		Source: req.Source, VerifiedAt: time.Now(),
	}
	if a.Path == "" {
		a.Path = fmt.Sprintf("/opt/opdeploy-repo/pkg/%s/%s/%s/%s-%s-%s.rpm",
			req.Name, req.Version, req.Arch, req.Name, req.Version, req.Arch)
	}
	if f, err := DetectPackageFormat(a.Path); err == nil {
		a.Format = f
	}
	if a.UploadMode == "" {
		a.UploadMode = "manual"
	}
	if err := c.DB.Create(&a).Error; err != nil {
		return a, "", err
	}
	_ = c.syncCatalog()
	c.Audit("repo.import", a.Name+"/"+a.Version+"/"+a.Arch, req.Role, model.EnvStaging, "成功", "sha256="+a.SHA256[:12]+"...")
	return a, c.downloadCmd(a), nil
}

func (c *Core) ListArtifacts() ([]model.Artifact, error) {
	var list []model.Artifact
	err := c.DB.Order("name, version, arch").Find(&list).Error
	return list, err
}

// Readiness 制品就绪三态（FR-11）
func (c *Core) Readiness(name, version, arch string) (string, string) {
	var a model.Artifact
	if err := c.DB.Where("name = ? AND version = ? AND arch = ?", name, version, arch).First(&a).Error; err == nil {
		return "ready", c.downloadCmd(a)
	}
	var anyArch model.Artifact
	if err := c.DB.Where("name = ? AND version = ? AND arch <> ?", name, version, arch).First(&anyArch).Error; err == nil {
		return "missing_arch", "该版本无 " + arch + " 制品，须 Buildx/QEMU 构建或换版本"
	}
	return "need_import", "公网下载并回灌仓库，或手工上传制品并登记 sha256"
}

func (c *Core) downloadCmd(a model.Artifact) string {
	switch a.Kind {
	case "image":
		return fmt.Sprintf("docker pull %s:%s  # 或 docker load -i %s", a.Name, a.Version, a.Path)
	default:
		u := c.artifactURL(a)
		if u == "" {
			u = "http://<repo-host>:8081/" + strings.TrimPrefix(a.Path, "/opt/opdeploy-repo")
		}
		return fmt.Sprintf("curl -fsSLO %s && sha256sum -c <<< '%s  %s'", u, a.SHA256, filepath.Base(a.Path))
	}
}

type CertRequest struct {
	Domain    string `json:"domain"`
	Mode      string `json:"mode"` // managed | external
	CertText  string `json:"cert_text,omitempty"`
	KeyText   string `json:"key_text,omitempty"`
	CertPath  string `json:"cert_path,omitempty"`
	KeyPath   string `json:"key_path,omitempty"`
	Role      string `json:"role"`
}

// UpsertCert FR-16 / 双模式：managed 加密托管；external 仅记录路径引用
func (c *Core) UpsertCert(req CertRequest) (model.Certificate, error) {
	if req.Role == model.RoleAuditor {
		return model.Certificate{}, errors.New("权限拦截：审计只读角色不可托管证书")
	}
	if req.Domain == "" || (req.Mode != "managed" && req.Mode != "external") {
		return model.Certificate{}, errors.New("domain 与 mode(managed|external) 为必填")
	}
	cert := model.Certificate{Domain: req.Domain, Mode: req.Mode}
	if req.Mode == "managed" {
		if strings.TrimSpace(req.CertText) == "" || strings.TrimSpace(req.KeyText) == "" {
			return cert, errors.New("managed 模式须提供证书与私钥内容（仅加密落盘，不回显）")
		}
		if c.Cfg.VaultKey == "" {
			return cert, errors.New("managed 模式须配置 VAULT_MASTER_KEY")
		}
		dir := filepath.Join(c.Cfg.CertRoot, req.Domain)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return cert, err
		}
		key, err := deriveKey(c.Cfg.VaultKey)
		if err != nil {
			return cert, err
		}
		for fname, content := range map[string]string{"server.crt": req.CertText, "server.key": req.KeyText} {
			enc, err := encryptAESGCM(key, []byte(content))
			if err != nil {
				return cert, err
			}
			if err := os.WriteFile(filepath.Join(dir, fname+".enc"), enc, 0o600); err != nil {
				return cert, err
			}
		}
		cert.CertPath = filepath.Join(dir, "server.crt.enc")
		cert.KeyPath = filepath.Join(dir, "server.key.enc")
		cert.Encrypted = true
	} else {
		if req.CertPath == "" || req.KeyPath == "" {
			return cert, errors.New("external 模式须提供现场证书与私钥路径")
		}
		cert.CertPath = req.CertPath
		cert.KeyPath = req.KeyPath
	}
	var exist model.Certificate
	if err := c.DB.Where("domain = ?", req.Domain).First(&exist).Error; err == nil {
		cert.ID = exist.ID
	}
	if err := c.DB.Save(&cert).Error; err != nil {
		return cert, err
	}
	c.Audit("cert.upsert", req.Domain, req.Role, model.EnvStaging, req.Mode, "私钥不入部署包与审计日志")
	return cert, nil
}

func (c *Core) ListCerts() ([]model.Certificate, error) {
	var list []model.Certificate
	err := c.DB.Order("id desc").Find(&list).Error
	return list, err
}

type HostRequest struct {
	IP      string `json:"ip"`
	Name    string `json:"name"`
	Arch    string `json:"arch"`
	CPU     int    `json:"cpu"`
	MemGB   int    `json:"mem_gb"`
	DiskGB  int    `json:"disk_gb"`
	NicMbps int    `json:"nic_mbps"`
	OS      string `json:"os"`
	Source  string `json:"source"` // Excel | 网段扫描 | CMDB
	CredRef string `json:"cred_ref"`
	Role    string `json:"role"`
}

// ImportHosts FR-14：三源并入，按 IP 去重
func (c *Core) ImportHosts(items []HostRequest) (int, error) {
	if len(items) == 0 {
		return 0, errors.New("无导入数据")
	}
	added := 0
	for _, it := range items {
		if it.IP == "" || it.Role == model.RoleAuditor {
			continue
		}
		if strings.Contains(strings.ToLower(it.CredRef), "password") {
			return added, errors.New("禁止在资源池中写入明文口令，仅允许 Vault 引用名")
		}
		h := model.Host{
			IP: it.IP, Name: it.Name, Arch: it.Arch, CPU: it.CPU, MemGB: it.MemGB,
			DiskGB: it.DiskGB, NicMbps: it.NicMbps, OS: it.OS, Source: it.Source, CredRef: it.CredRef,
		}
		var exist model.Host
		if err := c.DB.Where("ip = ?", it.IP).First(&exist).Error; err == nil {
			h.ID = exist.ID
			if err := c.DB.Save(&h).Error; err != nil {
				return added, err
			}
		} else {
			if err := c.DB.Create(&h).Error; err != nil {
				return added, err
			}
			added++
		}
	}
	c.Audit("resource.import", items[0].Source, items[0].Role, model.EnvStaging, "成功", fmt.Sprintf("导入 %d 台，按 IP 去重", len(items)))
	return added, nil
}

func (c *Core) ListHosts() ([]model.Host, error) {
	var list []model.Host
	err := c.DB.Order("ip").Find(&list).Error
	return list, err
}

func (c *Core) ListAudit() ([]model.AuditLog, error) {
	var list []model.AuditLog
	err := c.DB.Order("id desc").Limit(100).Find(&list).Error
	return list, err
}

// MCPServerTools 对外暴露的 MCP 工具声明（FR-15）；内置 Agent 工具轨迹见 Plan 响应与审计。
func (c *Core) MCPServerTools() []map[string]any {
	return []map[string]any{
		{"name": "plan.generate", "description": "对话需求解析并编译 playbook/配置/命令产物，执行 6 项静态门禁"},
		{"name": "deploy.execute", "description": "人工核对后调用 Ansible 执行并做双通道判定（生产需人审）"},
		{"name": "services.list", "description": "查询应用服务列表与配置版本"},
		{"name": "config.push", "description": "生成配置 diff、下发、reload、探针与失败自动回滚"},
		{"name": "repo.readiness", "description": "查询制品就绪三态并给出内网下载/回灌命令"},
		{"name": "repo.import", "description": "校验 sha256 后回灌制品入 catalog.json"},
		{"name": "resource.import", "description": "Excel/网段扫描/CMDB 资源池导入，按 IP 去重"},
	}
}

func deriveKey(master string) ([]byte, error) {
	sum := sha256.Sum256([]byte(master))
	return sum[:], nil
}
func encryptAESGCM(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func decryptAESGCM(key, cipherText []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(cipherText) < gcm.NonceSize() {
		return nil, errors.New("ciphertext too short")
	}
	nonce, data := cipherText[:gcm.NonceSize()], cipherText[gcm.NonceSize():]
	return gcm.Open(nil, nonce, data, nil)
}
