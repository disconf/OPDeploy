package core

import (
	"fmt"
	"strings"
)

// RepoFactItem 仓库内一个制品的权威事实，供 AI 精确匹配 name/version/arch 后直接取用 URL。
type RepoFactItem struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Arch       string `json:"arch"`
	Format     string `json:"format"`
	OS         string `json:"os"`
	URL        string `json:"url"`
	SHA256     string `json:"sha256"`
	InstallCmd string `json:"install_cmd"`
}

// RepoFacts 平台软件仓库事实快照（由 catalog/DB 实时生成，不是 AI 臆测）。
type RepoFacts struct {
	BaseURL string         `json:"base_url"`
	Count   int            `json:"count"`
	Items   []RepoFactItem `json:"items"`
}

// RepoFacts 读取当前已入库制品，附带可直接下载的完整 URL。
func (c *Core) RepoFacts() RepoFacts {
	f := RepoFacts{BaseURL: strings.TrimRight(c.Cfg.RepoBaseURL, "/"), Items: []RepoFactItem{}}
	views, err := c.ListArtifactViews()
	if err != nil {
		return f
	}
	for _, v := range views {
		f.Items = append(f.Items, RepoFactItem{
			Name: v.Name, Version: v.Version, Arch: v.Arch, Format: v.Format, OS: v.OS,
			URL: c.artifactURL(v.Artifact), SHA256: v.SHA256, InstallCmd: c.installCommand(v.Artifact, c.artifactURL(v.Artifact)),
		})
	}
	f.Count = len(f.Items)
	return f
}

// RepoFactsText 生成注入 AI 提示词的权威仓库事实与硬性约束。
// 用户只需说"软件在软件仓库"+名称/版本/架构，AI 即可从清单定位完整下载地址。
func (c *Core) RepoFactsText() string {
	f := c.RepoFacts()
	var sb strings.Builder
	sb.WriteString("===== 平台软件仓库事实（平台自动注入的权威数据，禁止臆测或向用户追问仓库地址）=====\n")
	sb.WriteString("仓库根地址（目标机可访问）：" + f.BaseURL + "\n")
	sb.WriteString(fmt.Sprintf("已入库制品 %d 项：\n", f.Count))
	if f.Count == 0 {
		sb.WriteString("（当前为空：需在「软件仓库」手动上传或 URL 拉取制品）\n")
	}
	const maxItems = 60
	for i, a := range f.Items {
		if i >= maxItems {
			sb.WriteString(fmt.Sprintf("...[其余 %d 项已省略，可让用户在软件仓库页查询]\n", f.Count-maxItems))
			break
		}
		sb.WriteString(fmt.Sprintf("- name=%s version=%s arch=%s format=%s os=%s\n  url=%s\n  sha256=%s\n  install=%s\n",
			a.Name, a.Version, a.Arch, a.Format, a.OS, a.URL, a.SHA256, a.InstallCmd))
	}
	sb.WriteString("===== 软件仓库使用硬性约束 =====\n")
	sb.WriteString("1. 用户说「软件在软件仓库」或给出名称/版本/架构时，必须仅在上表按 name/version/arch 精确匹配，产物中直接使用该条目的完整 url；不得自拟、猜测或占位（禁止 http://172.28.68.1/opdeploy-repo、<repo-host>、example.com、OPDEPLOY_REPO_URL 变量之类写法），也不得在 questions 中向用户索要仓库 IP/端口/路径。\n")
	sb.WriteString("2. 平台软件仓库是按 catalog 提供静态文件的仓库，不要求 repodata/createrepo；禁止要求用户确认 repodata、createrepo --update 或 curl -I <repo>/repodata/repomd.xml，也禁止把这类确认写成 questions 或产物里的阻断任务。\n")
	sb.WriteString("3. 依赖安装使用目标机真实包管理器；需要离线 rpm/deb/源码包时引用上表 url（或同类已入库制品），并用 sha256 校验；禁止从公网下载未入库的包。\n")
	sb.WriteString("4. 仅当上表确实缺少所需 name/version/arch 的制品时，才在 questions 中写明「缺哪个制品」并给出在「软件仓库」手动上传 / URL 拉取的回灌指引，不得伪造 URL 或版本。\n")
	return sb.String()
}
