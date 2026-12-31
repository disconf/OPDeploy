package api

import (
	"errors"
	"net/http"

	"opdeploy/internal/core"

	"github.com/gin-gonic/gin"
)

// uploadPackage 手动上传 rpm / deb / tar.gz 软件包，流式落盘 + sha256 + catalog 登记。
func (s *Server) uploadPackage(g *gin.Context) {
	// 比单包上限略放宽，留给 multipart 边界头
	g.Request.Body = http.MaxBytesReader(g.Writer, g.Request.Body, (2<<30)+(1<<20))
	fh, err := g.FormFile("file")
	if err != nil {
		fail(g, errors.New("缺少上传文件字段 file"))
		return
	}
	meta := core.PackageMeta{
		Name:    g.PostForm("name"),
		Version: g.PostForm("version"),
		Arch:    g.PostForm("arch"),
		OS:      g.PostForm("os"),
		Format:  g.PostForm("format"),
	}
	src, err := fh.Open()
	if err != nil {
		fail(g, err)
		return
	}
	defer src.Close()
	view, err := s.Core.SaveUploadedPackage(fh.Filename, src, meta, s.role(g))
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}

// fetchPackage 从下载链接直接拉取软件包到仓库。
func (s *Server) fetchPackage(g *gin.Context) {
	var req core.FetchPackageRequest
	if err := g.ShouldBindJSON(&req); err != nil {
		fail(g, err)
		return
	}
	if req.Role == "" {
		req.Role = s.role(g)
	}
	view, err := s.Core.FetchPackageFromURL(g.Request.Context(), req.URL, req.Meta, req.Role)
	if err != nil {
		fail(g, err)
		return
	}
	g.JSON(http.StatusOK, view)
}
