package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opdeploy/internal/core"
)

func uploadRequest(t *testing.T, r http.Handler, filename, content string, meta map[string]string, role string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range meta {
		_ = mw.WriteField(k, v)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(content))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/repo/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-OPDeploy-Role", role)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestRepoUploadAndFetchPackages(t *testing.T) {
	r, c := setup(t)

	// 1. 上传 rpm：自动推断 name/version/arch，sha256 与安装命令正确
	rpm := "fake-rpm-content-for-nginx-1.27.2"
	sum := sha256.Sum256([]byte(rpm))
	w := uploadRequest(t, r, "nginx-1.27.2-1.el7.x86_64.rpm", rpm, nil, "engineer")
	if w.Code != 200 {
		t.Fatalf("rpm upload=%d %s", w.Code, w.Body.String())
	}
	var a core.ArtifactView
	_ = json.Unmarshal(w.Body.Bytes(), &a)
	if a.Format != "rpm" || a.Name != "nginx" || a.Version != "1.27.2" || a.Arch != "x86_64" ||
		a.SHA256 != hex.EncodeToString(sum[:]) || a.FileSize != int64(len(rpm)) {
		t.Fatalf("rpm metadata wrong: %+v", a)
	}
	if !strings.Contains(a.URL, "/pkg/rpm/nginx/1.27.2/x86_64/nginx-1.27.2-1.el7.x86_64.rpm") ||
		!strings.Contains(a.InstallCmd, "yum install -y") {
		t.Fatalf("rpm url/cmd wrong: %+v", a)
	}
	// 文件确实落在仓库目录
	if _, err := os.Stat(filepath.Join(c.Cfg.RepoRoot, filepath.FromSlash(a.Path))); err != nil {
		t.Fatalf("rpm file not stored: %v", err)
	}
	// 重复上传拒绝
	if w = uploadRequest(t, r, "nginx-1.27.2-1.el7.x86_64.rpm", rpm, nil, "engineer"); w.Code != 400 {
		t.Fatalf("duplicate rpm should fail: %d", w.Code)
	}

	// 2. 上传 deb（Ubuntu/Debian）
	deb := "fake-deb-content"
	w = uploadRequest(t, r, "redis_7.2.4-1ubuntu1_amd64.deb", deb, nil, "engineer")
	if w.Code != 200 {
		t.Fatalf("deb upload=%d %s", w.Code, w.Body.String())
	}
	var d core.ArtifactView
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	if d.Format != "deb" || d.Name != "redis" || d.Version != "7.2.4" || d.Arch != "amd64" ||
		!strings.Contains(d.InstallCmd, "apt-get install -y") {
		t.Fatalf("deb metadata wrong: %+v", d)
	}

	// 3. 上传 tar.gz（源码编译包）
	src := "fake-source-tarball"
	w = uploadRequest(t, r, "kafka-3.8.0.tar.gz", src, nil, "engineer")
	if w.Code != 200 {
		t.Fatalf("tar.gz upload=%d %s", w.Code, w.Body.String())
	}
	var s core.ArtifactView
	_ = json.Unmarshal(w.Body.Bytes(), &s)
	if s.Format != "tar.gz" || s.Kind != "source" || s.Name != "kafka" || s.Version != "3.8.0" ||
		!strings.Contains(s.InstallCmd, "./configure") {
		t.Fatalf("source metadata wrong: %+v", s)
	}

	// 4. 非法格式与审计只读拦截
	if w = uploadRequest(t, r, "evil.exe", "MZ", nil, "engineer"); w.Code != 400 {
		t.Fatalf("exe should be rejected: %d", w.Code)
	}
	if w = uploadRequest(t, r, "curl-8.9.0.tar.gz", "x", nil, "auditor"); w.Code != 400 {
		t.Fatalf("auditor upload should be blocked: %d", w.Code)
	}

	// 5. URL 下载入库（本地测试桩，仅测试中放开 loopback）
	payload := "download-from-url-content"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/pkg/keepalived-2.3.1.tar.gz" {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer remote.Close()
	c.AllowLoopbackFetch = true
	w = post(t, r, "/api/v1/repo/fetch", map[string]any{
		"url": remote.URL + "/pkg/keepalived-2.3.1.tar.gz?token=should-not-be-logged",
	}, "engineer", "staging")
	if w.Code != 200 {
		t.Fatalf("fetch=%d %s", w.Code, w.Body.String())
	}
	var f core.ArtifactView
	_ = json.Unmarshal(w.Body.Bytes(), &f)
	if f.Name != "keepalived" || f.Version != "2.3.1" || f.UploadMode != "url" ||
		f.SHA256 != func() string { v := sha256.Sum256([]byte(payload)); return hex.EncodeToString(v[:]) }() {
		t.Fatalf("fetch metadata wrong: %+v", f)
	}
	if strings.Contains(f.Source, "should-not-be-logged") {
		t.Fatalf("URL query token leaked into source: %s", f.Source)
	}

	// 6. 默认 SSRF 防护：环回地址必须被拒绝
	c.AllowLoopbackFetch = false
	w = post(t, r, "/api/v1/repo/fetch", map[string]any{
		"url": remote.URL + "/pkg/x-1.0.0.tar.gz",
	}, "engineer", "staging")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "安全拦截") {
		t.Fatalf("loopback fetch should be blocked: %d %s", w.Code, w.Body.String())
	}

	// 7. 列表接口返回附件 URL 与安装命令
	w = get(t, r, "/api/v1/repo")
	if w.Code != 200 {
		t.Fatalf("list repo=%d", w.Code)
	}
	var list []core.ArtifactView
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list) != 4 {
		t.Fatalf("expected 4 artifacts, got %d", len(list))
	}
	// 8. catalog.json 落盘
	if _, err := os.Stat(filepath.Join(c.Cfg.RepoRoot, "catalog.json")); err != nil {
		t.Fatalf("catalog.json missing: %v", err)
	}
}
