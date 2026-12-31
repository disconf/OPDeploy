package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"opdeploy/internal/model"
)

const (
	maxPackageSize = int64(2 << 30) // 单包上限 2GB
	fetchTimeout   = 10 * time.Minute
)

// PackageMeta 软件包元数据；空字段由文件名自动推断，用户填写优先。
type PackageMeta struct {
	Name    string `json:"name" form:"name"`
	Version string `json:"version" form:"version"`
	Arch    string `json:"arch" form:"arch"`
	OS      string `json:"os" form:"os"`
	Format  string `json:"format" form:"format"` // rpm | deb | tar.gz（由扩展名最终决定）
}

// ArtifactView 仓库制品视图：附带可直接使用的仓库 URL 与安装命令。
type ArtifactView struct {
	model.Artifact
	URL         string `json:"url"`
	DownloadCmd string `json:"download_cmd"`
	InstallCmd  string `json:"install_cmd"`
}

// FetchPackageRequest URL 拉取入库请求。
type FetchPackageRequest struct {
	URL  string       `json:"url"`
	Meta PackageMeta  `json:"meta"`
	Role string       `json:"role"`
}

var (
	reSafeName = regexp.MustCompile(`[^A-Za-z0-9._+-]`)
	reRPMArch  = regexp.MustCompile(`(?i)(x86_64|aarch64|arm64|armv7hl|i686|noarch|ppc64le|s390x)$`)
	reMainVer  = regexp.MustCompile(`^\d+(?:\.\d+)+`)
	reEL       = regexp.MustCompile(`(?i)\bel(\d+)\b`)
	reHashExt  = regexp.MustCompile(`\.(rpm|deb|tar\.gz|tgz)$`)
)

// DetectPackageFormat 从文件名判定支持的包格式，拒绝其他类型。
func DetectPackageFormat(filename string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(filename))
	switch {
	case strings.HasSuffix(lower, ".rpm"):
		return "rpm", nil
	case strings.HasSuffix(lower, ".deb"):
		return "deb", nil
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return "tar.gz", nil
	default:
		return "", errors.New("仅支持 .rpm（CentOS/RHEL）、.deb（Ubuntu/Debian）、.tar.gz/.tgz（源码编译包）")
	}
}

// InferPackageMeta 从包名推断 name/version/arch/os。
func InferPackageMeta(filename string) PackageMeta {
	format, err := DetectPackageFormat(filename)
	if err != nil {
		return PackageMeta{Format: ""}
	}
	base := filepath.Base(filename)
	lower := strings.ToLower(base)
	m := PackageMeta{Format: format, Arch: "noarch", OS: "Linux"}
	switch format {
	case "rpm":
		stem := strings.TrimSuffix(base, base[len(base)-4:])
		if a := reRPMArch.FindString(stem); a != "" {
			m.Arch = strings.ToLower(a)
			stem = stem[:len(stem)-len(a)]
			stem = strings.TrimSuffix(stem, "-")
		}
		parts := strings.SplitN(stem, "-", 2)
		m.Name = cleanMeta(parts[0])
		if len(parts) > 1 {
			if v := reMainVer.FindString(parts[1]); v != "" {
				m.Version = v
			} else {
				m.Version = cleanMeta(parts[1])
			}
			if e := reEL.FindStringSubmatch(parts[1]); len(e) > 1 {
				m.OS = "CentOS/RHEL " + e[1]
			}
		}
		if strings.Contains(lower, "ubuntu") {
			m.OS = "Ubuntu"
		} else if strings.Contains(lower, "debian") {
			m.OS = "Debian"
		}
	case "deb":
		stem := strings.TrimSuffix(base, ".deb")
		parts := strings.Split(stem, "_")
		if len(parts) >= 1 {
			m.Name = cleanMeta(parts[0])
		}
		if len(parts) >= 2 {
			if v := reMainVer.FindString(parts[1]); v != "" {
				m.Version = v
			} else {
				m.Version = cleanMeta(parts[1])
			}
			if strings.Contains(strings.ToLower(parts[1]), "ubuntu") {
				m.OS = "Ubuntu"
			} else if strings.Contains(strings.ToLower(parts[1]), "debian") {
				m.OS = "Debian"
			}
		}
		if len(parts) >= 3 {
			m.Arch = cleanMeta(parts[2])
		}
	case "tar.gz":
		stem := strings.TrimSuffix(strings.TrimSuffix(base, ".tar.gz"), ".tgz")
		parts := strings.SplitN(stem, "-", 2)
		m.Name = cleanMeta(parts[0])
		if len(parts) > 1 {
			if v := reMainVer.FindString(parts[1]); v != "" {
				m.Version = v
			} else {
				m.Version = cleanMeta(parts[1])
			}
		}
		m.Arch = "src"
		m.OS = "any"
	}
	return m
}

func cleanMeta(s string) string {
	return reSafeName.ReplaceAllString(strings.TrimSpace(s), "_")
}

func normalizeMeta(filename string, supplied PackageMeta) (PackageMeta, error) {
	if _, err := DetectPackageFormat(filename); err != nil {
		return PackageMeta{}, err
	}
	inferred := InferPackageMeta(filename)
	meta := inferred
	if v := cleanMeta(supplied.Name); v != "" {
		meta.Name = v
	}
	if v := cleanMeta(supplied.Version); v != "" {
		meta.Version = v
	}
	if v := cleanMeta(supplied.Arch); v != "" {
		meta.Arch = v
	}
	if v := strings.TrimSpace(supplied.OS); v != "" {
		meta.OS = v
	}
	if meta.Name == "" || meta.Version == "" {
		return meta, errors.New("无法从文件名推断名称与版本，请手动填写 name/version")
	}
	if strings.EqualFold(meta.Version, "latest") {
		return meta, errors.New("禁止导入 latest 浮动版本")
	}
	if meta.Arch == "" {
		meta.Arch = "noarch"
	}
	return meta, nil
}

func packageKind(format string) string {
	if format == "tar.gz" {
		return "source"
	}
	return "pkg"
}

func packageDir(format string) string {
	switch format {
	case "rpm":
		return "pkg/rpm"
	case "deb":
		return "pkg/deb"
	default:
		return "pkg/src"
	}
}

func relRepoPath(repoRoot, p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for _, prefix := range []string{"/opt/opdeploy-repo/", "/repo/", repoRoot + "/"} {
		if strings.HasPrefix(p, prefix) {
			p = strings.TrimPrefix(p, prefix)
			break
		}
	}
	p = strings.TrimPrefix(p, "/")
	if strings.Contains(p, "..") {
		return ""
	}
	return p
}

func (c *Core) artifactURL(a model.Artifact) string {
	rel := relRepoPath(c.Cfg.RepoRoot, a.Path)
	if rel == "" {
		return ""
	}
	base := strings.TrimRight(c.Cfg.RepoBaseURL, "/")
	segs := strings.Split(rel, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return base + "/" + strings.Join(segs, "/")
}

func (c *Core) installCommand(a model.Artifact, repoURL string) string {
	filename := path.Base(strings.ReplaceAll(a.Path, "\\", "/"))
	switch a.Format {
	case "rpm":
		return fmt.Sprintf("curl -fsSLO %s && yum install -y ./%s  # yum 自动解析依赖", repoURL, filename)
	case "deb":
		return fmt.Sprintf("curl -fsSLO %s && apt-get update && apt-get install -y ./%s  # apt 自动解析依赖", repoURL, filename)
	case "tar.gz":
		stem := strings.TrimSuffix(strings.TrimSuffix(filename, ".tar.gz"), ".tgz")
		return fmt.Sprintf("curl -fsSLO %s && tar -xzf %s && cd %s && ./configure && make -j$(nproc) && make install  # 源码编译，按项目文档调整", repoURL, filename, stem)
	case "image":
		return fmt.Sprintf("docker pull %s:%s", a.Name, a.Version)
	default:
		return c.downloadCmd(a)
	}
}

// ArtifactView 包装制品并附仓库 URL 与安装命令。
func (c *Core) ArtifactView(a model.Artifact) ArtifactView {
	u := c.artifactURL(a)
	return ArtifactView{
		Artifact:    a,
		URL:         u,
		DownloadCmd: c.downloadCmd(a),
		InstallCmd:  c.installCommand(a, u),
	}
}

// ListArtifactViews 返回带安装命令的仓库制品列表。
func (c *Core) ListArtifactViews() ([]ArtifactView, error) {
	list, err := c.ListArtifacts()
	if err != nil {
		return nil, err
	}
	out := make([]ArtifactView, 0, len(list))
	for _, a := range list {
		out = append(out, c.ArtifactView(a))
	}
	return out, nil
}

// SaveUploadedPackage 接收 multipart 上传流，分类落盘、计算 sha256 并登记 catalog。
func (c *Core) SaveUploadedPackage(filename string, reader io.Reader, meta PackageMeta, role string) (ArtifactView, error) {
	if role == model.RoleAuditor {
		return ArtifactView{}, errors.New("权限拦截：审计只读角色不可上传软件包")
	}
	filename = filepath.Base(strings.TrimSpace(filename))
	meta, err := normalizeMeta(filename, meta)
	if err != nil {
		return ArtifactView{}, err
	}
	return c.storePackage(reader, filename, meta, "upload", "upload", role)
}

// FetchPackageFromURL 从下载链接直接拉取软件包到仓库；拒绝本机/环回/云元数据地址防 SSRF。
func (c *Core) FetchPackageFromURL(ctx context.Context, rawURL string, meta PackageMeta, role string) (ArtifactView, error) {
	if role == model.RoleAuditor {
		return ArtifactView{}, errors.New("权限拦截：审计只读角色不可拉取软件包")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ArtifactView{}, errors.New("下载链接必须为合法的 http:// 或 https:// 地址")
	}
	if !c.AllowLoopbackFetch && blockedFetchHost(u.Hostname()) {
		return ArtifactView{}, errors.New("安全拦截：禁止从本机、环回地址或云元数据地址下载")
	}
	client := &http.Client{
		Timeout: fetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			if !c.AllowLoopbackFetch && blockedFetchHost(req.URL.Hostname()) {
				return errors.New("安全拦截：重定向目标为受限地址")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return ArtifactView{}, err
	}
	req.Header.Set("User-Agent", "OPDeploy-RepoFetch/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return ArtifactView{}, fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ArtifactView{}, fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	filename := fetchFilename(u.Path, resp.Header.Get("Content-Disposition"))
	if filename == "" {
		return ArtifactView{}, errors.New("无法从下载链接识别包名与类型；请让链接以 .rpm / .deb / .tar.gz 结尾")
	}
	meta, err = normalizeMeta(filename, meta)
	if err != nil {
		return ArtifactView{}, err
	}
	// 原始 URL 仅保留 scheme+host+path，避免 query 中的临时 token 落到审计日志
	safeSource := u.Scheme + "://" + u.Host + u.Path
	return c.storePackage(resp.Body, filename, meta, safeSource, "url", role)
}

func fetchFilename(urlPath, disposition string) string {
	if _, params, err := mime.ParseMediaType(disposition); err == nil {
		if name := params["filename"]; name != "" {
			return filepath.Base(name)
		}
		if name := params["filename*"]; name != "" {
			return filepath.Base(strings.TrimPrefix(name, "UTF-8''"))
		}
	}
	base := path.Base(urlPath)
	if reHashExt.MatchString(strings.ToLower(base)) {
		return base
	}
	return ""
}

func blockedFetchHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	check := func(ip net.IP) bool {
		if ip == nil {
			return false
		}
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return true
		}
		// 常见云元数据地址
		return ip.Equal(net.ParseIP("169.254.169.254")) || ip.Equal(net.ParseIP("100.100.100.200"))
	}
	if ip := net.ParseIP(h); ip != nil {
		return check(ip)
	}
	ips, err := net.LookupIP(h)
	if err != nil {
		return true // 解析失败则拒绝，避免不可控目标
	}
	for _, ip := range ips {
		if check(ip) {
			return true
		}
	}
	return false
}

func (c *Core) storePackage(reader io.Reader, filename string, meta PackageMeta, source, uploadMode, role string) (ArtifactView, error) {
	var exist model.Artifact
	err := c.DB.Where("name = ? AND version = ? AND arch = ? AND kind = ? AND format = ?",
		meta.Name, meta.Version, meta.Arch, packageKind(meta.Format), meta.Format).First(&exist).Error
	if err == nil {
		return c.ArtifactView(exist), fmt.Errorf("制品 %s %s (%s/%s) 已存在，禁止覆盖；请提升版本号或换架构", meta.Name, meta.Version, meta.Arch, meta.Format)
	}

	relDir := path.Join(packageDir(meta.Format), cleanMeta(meta.Name), cleanMeta(meta.Version), cleanMeta(meta.Arch))
	absDir := filepath.Join(c.Cfg.RepoRoot, filepath.FromSlash(relDir))
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return ArtifactView{}, err
	}
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	tmp := filepath.Join(absDir, ".upload-"+hex.EncodeToString(buf)+".part")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return ArtifactView{}, err
	}
	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hasher), io.LimitReader(reader, maxPackageSize+1))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return ArtifactView{}, copyErr
		}
		return ArtifactView{}, closeErr
	}
	if n > maxPackageSize {
		_ = os.Remove(tmp)
		return ArtifactView{}, errors.New("软件包超过 2GB 上限")
	}
	if n == 0 {
		_ = os.Remove(tmp)
		return ArtifactView{}, errors.New("软件包为空文件")
	}
	relPath := path.Join(relDir, cleanMeta(filename))
	final := filepath.Join(absDir, cleanMeta(filename))
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return ArtifactView{}, err
	}
	a := model.Artifact{
		Name: meta.Name, Version: meta.Version, Arch: meta.Arch, OS: meta.OS,
		Kind: packageKind(meta.Format), Format: meta.Format, Path: relPath,
		FileSize: n, SHA256: hex.EncodeToString(hasher.Sum(nil)),
		Source: source, UploadMode: uploadMode, VerifiedAt: time.Now(),
	}
	if err := c.DB.Create(&a).Error; err != nil {
		_ = os.Remove(final)
		return ArtifactView{}, err
	}
	_ = c.syncCatalog()
	c.Audit("repo.package_add", a.Name+"/"+a.Version+"/"+a.Arch+"/"+a.Format,
		role, model.EnvStaging, uploadMode, fmt.Sprintf("size=%s sha256=%s...", formatBytes(n), a.SHA256[:12]))
	return c.ArtifactView(a), nil
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'f', 2, 64) + "GiB"
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 2, 64) + "MiB"
	case n >= 1<<10:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + "KiB"
	default:
		return strconv.FormatInt(n, 10) + "B"
	}
}
