package compiler

import (
	"fmt"
	"strings"

	"opdeploy/internal/agent"
)

// Artifacts 左侧产物工作区（FR-02/FR-03）
type Artifacts struct {
	Files map[string]string `json:"files"`
}

// ArtifactDecision 制品来源决策结果（软件仓库优先 → 公网 rpm → 系统 yum）
type ArtifactDecision struct {
	Source   string `json:"source"` // local_repo | public_rpm | yum
	Reason   string `json:"reason"`
	Package  string `json:"package,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	RepoBase string `json:"repo_base,omitempty"`
}

// CompileNginx 按槽位生成 5 份待审文件 + 7 类 Playbook 任务。
func CompileNginx(s agent.Slots, repoBase string) Artifacts {
	return CompileNginxWith(s, repoBase, ArtifactDecision{Source: "auto"})
}

// CompileNginxWith 按制品来源决策生成确定性产物；版本、端口、路径全部外置为变量。
func CompileNginxWith(s agent.Slots, repoBase string, d ArtifactDecision) Artifacts {
	if repoBase == "" {
		repoBase = "http://127.0.0.1:8081/pkg/nginx"
	}
	name := s.Service
	if name == "" {
		name = "nginx"
	}
	arch := s.Arch
	if arch == "" {
		arch = "x86_64"
	}
	osName := s.OS
	if osName == "" {
		osName = "CentOS 7/8/Stream 9 · Ubuntu 20.04/22.04"
	}
	ssl := has(s.Features, "SSL")
	proxy := has(s.Features, "反向代理")
	static := has(s.Features, "静态页面") || (!proxy && !ssl)
	upstream := s.Upstream
	if upstream == "" {
		upstream = "127.0.0.1:8080"
	}
	workers := s.Workers
	if workers <= 0 {
		workers = 2
	}
	ports := s.Ports
	if len(ports) == 0 {
		ports = []int{80}
		if ssl {
			ports = []int{80, 443}
		}
	}
	portList := make([]string, 0, len(ports))
	for _, p := range ports {
		portList = append(portList, fmt.Sprintf("%d", p))
	}
	portStr := strings.Join(portList, ", ")

	// 制品来源：默认先软件仓库，无匹配则公网官方源 yum，最后系统源 yum
	source := d.Source
	if source == "" || source == "auto" {
		source = "public_rpm"
	}
	pkgName := d.Package
	if pkgName == "" {
		pkgName = fmt.Sprintf("nginx-%s-1.el7.ngx.%s.rpm", s.Version, arch)
	}
	sha := d.SHA256
	if sha == "" {
		sha = "REPLACE_WITH_CATALOG_SHA256"
	}
	pkgRepoBase := d.RepoBase
	if pkgRepoBase == "" {
		pkgRepoBase = repoBase
	}

	defaults := fmt.Sprintf(`# 现场仅改本文件变量，不改 playbook 逻辑
nginx_version: "%s"
nginx_arch: "%s"
# 制品来源：local_repo（软件仓库匹配 rpm）→ public_rpm（公网官方源 rpm）→ yum（系统源）
# 决策：%s
nginx_artifact_source: "%s"
nginx_repo_base: "%s"
nginx_package: "%s"
nginx_package_sha256: "%s"
nginx_yum_package: "nginx-%s*"
# 基础依赖由包管理器自动解析；nginx 运行依赖由 yum/dnf 安装 rpm 时自动补齐
nginx_dependencies:
  - curl
  - wget
  - ca-certificates
nginx_worker_processes: %d
nginx_http_port: %d
nginx_ssl_port: %d
nginx_ssl_enabled: %s
nginx_static_root: "/var/www/html"
nginx_upstream: "%s"
nginx_cert_path: "/etc/nginx/certs/server.crt"
nginx_key_path: "/etc/nginx/certs/server.key"
nginx_conf_path: "/etc/nginx/nginx.conf"
nginx_log_dir: "/var/log/nginx"
nginx_service: "nginx"
`, s.Version, arch, d.Reason, source, pkgRepoBase, pkgName, sha, s.Version,
		workers, ports[0], lastPort(ports), boolYAML(ssl), upstream)

	conf := fmt.Sprintf(`# 由 OPDeploy 按需求槽位编译，人工核对后下发
user  nginx;
worker_processes  {{ nginx_worker_processes }};
error_log  {{ nginx_log_dir }}/error.log  warn;
pid        /var/run/nginx.pid;

events {
    worker_connections  1024;
}

http {
    include       /etc/nginx/mime.types;
    default_type  application/octet-stream;
    log_format  main  '$remote_addr - $remote_user [$time_local] "$request" '
                      '$status $body_bytes_sent "$http_referer"';
    access_log  {{ nginx_log_dir }}/access.log  main;
    sendfile        on;
    keepalive_timeout  65;

    server {
        listen       {{ nginx_http_port }};
        server_name  _;
        access_log  {{ nginx_log_dir }}/access.log  main;
%s%s    }
%s}
`, staticBlock(static), proxyBlock(proxy), sslServerBlock(ssl))

	playbook := fmt.Sprintf(`---
# ① 依赖安装 → ② 安装部署（软件仓库→公网 rpm→系统源 yum，包管理器自动解决依赖）
# ③ 配置下发 → ④ 部署状态检查 → ⑤ 存活性检查 → ⑥ 启停/重载 → ⑦ 日志与命令说明
- name: OPDeploy - %s %s (%s)
  hosts: target
  become: true
  vars_files:
    - roles/%s/defaults/main.yml
  tasks:
    - name: ① 依赖安装 - 校验目标架构并断言
      command: uname -m
      register: host_arch
      changed_when: false
    - name: ① 依赖安装 - 架构断言
      assert:
        that: "host_arch.stdout == nginx_arch"
        fail_msg: "架构不匹配：{{ host_arch.stdout }} != {{ nginx_arch }}；禁止拉取错误架构制品"

    - name: ① 依赖安装 - 安装基础工具（yum/dnf/apt 自动解析依赖树）
      package:
        name: "{{ nginx_dependencies }}"
        state: present
      when: not ansible_check_mode

    - name: ② 安装部署 - [软件仓库] 优先下载匹配 rpm
      get_url:
        url: "{{ nginx_repo_base }}/{{ nginx_package }}"
        dest: "/tmp/{{ nginx_package }}"
        mode: "0644"
      when: not ansible_check_mode and nginx_artifact_source == 'local_repo' and nginx_package | length > 0 and nginx_package_sha256 | length == 64
      register: pkg_get
      ignore_errors: true
    - name: ② 安装部署 - [软件仓库] sha256 校验
      command: "sha256sum /tmp/{{ nginx_package }}"
      when: not ansible_check_mode and pkg_get is succeeded and nginx_artifact_source == 'local_repo'
      register: pkg_sum
      changed_when: false
    - name: ② 安装部署 - [软件仓库] 校验和不符即阻断
      assert:
        that: "pkg_sum.stdout.split()[0] == nginx_package_sha256"
        fail_msg: "制品 sha256 与 catalog 不一致，拒绝安装"
      when: not ansible_check_mode and pkg_get is succeeded and nginx_artifact_source == 'local_repo'
    - name: ② 安装部署 - [软件仓库] 安装 rpm（yum/dnf 自动补齐依赖）
      package:
        name: "/tmp/{{ nginx_package }}"
        state: present
        disable_gpg_check: true
      when: not ansible_check_mode and pkg_get is succeeded and nginx_artifact_source == 'local_repo'
      register: local_install
      ignore_errors: true

    - name: ② 安装部署 - [公网] 仓库无匹配时配置 nginx 官方 yum 源
      yum_repository:
        name: nginx-official
        description: nginx official packages
        baseurl: "https://nginx.org/packages/centos/{{ ansible_distribution_major_version }}/$basearch/"
        gpgcheck: false
        enabled: true
      when: >-
        not ansible_check_mode and ansible_os_family == 'RedHat' and (
          nginx_artifact_source == 'public_rpm'
          or (nginx_artifact_source == 'local_repo' and (pkg_get is not succeeded or local_install is failed))
        )
      register: official_repo
      ignore_errors: true
    - name: ② 安装部署 - [公网] 从官方源安装锁定版本 rpm（自动解决依赖）
      package:
        name: "{{ nginx_yum_package }}"
        state: present
        disable_gpg_check: true
      when: >-
        not ansible_check_mode and ansible_os_family == 'RedHat' and (
          nginx_artifact_source == 'public_rpm'
          or (nginx_artifact_source == 'local_repo' and (pkg_get is not succeeded or local_install is failed))
        )
      register: public_install
      ignore_errors: true

    - name: ② 安装部署 - [系统源] 兜底安装锁定版本（自动解决依赖）
      package:
        name: "{{ nginx_yum_package }}"
        state: present
      when: "not ansible_check_mode and (nginx_artifact_source == 'yum' or public_install is failed or (nginx_artifact_source == 'local_repo' and pkg_get is not succeeded))"
      register: yum_install
      ignore_errors: true

    - name: ② 安装部署 - 确认 nginx 已安装并锁定版本
      command: nginx -v
      register: nginx_ver
      changed_when: false
      ignore_errors: true
      when: not ansible_check_mode
    - name: ② 安装部署 - 安装失败阻断与版本锁定断言
      assert:
        that: "'nginx/' ~ nginx_version in ((nginx_ver.stderr | default('')) + (nginx_ver.stdout | default('')))"
        fail_msg: "未成功安装锁定版本 nginx {{ nginx_version }}（当前：{{ nginx_ver.stderr | default('') }}{{ nginx_ver.stdout | default('') }}）；请回灌匹配 rpm、检查 yum 源与依赖，或先清理目标机上非包管理器安装的旧 nginx"
      when: not ansible_check_mode

    - name: ③ 配置文件下发 - 确保 nginx 运行用户存在
      user:
        name: nginx
        system: true
        shell: /sbin/nologin
        create_home: false
      when: not ansible_check_mode

    - name: ③ 配置文件下发 - 确保静态根目录存在
      file:
        path: "{{ nginx_static_root }}"
        state: directory
        owner: root
        group: root
        mode: "0755"
      when: not ansible_check_mode
    - name: ③ 配置文件下发 - 默认首页（已存在则不覆盖）
      copy:
        dest: "{{ nginx_static_root }}/index.html"
        content: "<html><body><h1>OPDeploy nginx {{ nginx_version }}</h1></body></html>\n"
        owner: root
        group: root
        mode: "0644"
        force: false
      when: not ansible_check_mode

    - name: ③ 配置文件下发 - 渲染 nginx.conf.j2
      template:
        src: roles/%s/templates/nginx.conf.j2
        dest: "{{ nginx_conf_path }}"
        owner: root
        group: root
        mode: "0644"
      notify: reload nginx
      tags: ["config"]

    - name: ④ 部署状态检查 - 语法校验
      command: nginx -t
      register: nginx_syntax
      changed_when: false
      when: not ansible_check_mode
    - name: ④ 部署状态检查 - systemd 服务状态
      systemd_service:
        name: "{{ nginx_service }}"
        state: started
        enabled: true
      notify: reload nginx

    - name: ⑤ 存活性检查 - HTTP 端口探针（双通道判定）
      uri:
        url: "http://127.0.0.1:{{ nginx_http_port }}/"
        status_code: 200
        return_content: false
      register: probe
      until: probe.status == 200
      retries: 10
      delay: 3
    - name: ⑤ 存活性检查 - 确认 nginx 进程存活
      command: pgrep -x nginx
      changed_when: false

    - name: ⑦ 日志输出位置与配置修改命令说明
      debug:
        msg:
          - "日志目录：{{ nginx_log_dir }}（access.log / error.log）"
          - "配置文件：{{ nginx_conf_path }}；修改后执行：ansible-playbook -i inventory playbook.yml --tags config"
          - "启停命令：systemctl start|stop|reload {{ nginx_service }}"
          - "制品来源：{{ nginx_artifact_source }}；对应平台命令清单见 commands.sh"
      tags: ["info"]

    - name: ⑥ 启动/停止/重载 - 停止服务（仅 --tags stop）
      systemd_service:
        name: "{{ nginx_service }}"
        state: stopped
      tags: ["stop", "never"]
    - name: ⑥ 启动/停止/重载 - 启动服务（仅 --tags start）
      systemd_service:
        name: "{{ nginx_service }}"
        state: started
      tags: ["start", "never"]
    - name: ⑥ 启动/停止/重载 - 重载服务（仅 --tags reload）
      systemd_service:
        name: "{{ nginx_service }}"
        state: reloaded
      tags: ["reload", "never"]

  handlers:
    - name: reload nginx
      systemd_service:
        name: "{{ nginx_service }}"
        state: reloaded
`, name, s.Version, strings.ToUpper(arch), name, name)

	commands := fmt.Sprintf(`#!/usr/bin/env bash
# ① 启动 / 停止 / 重载 / 语法检查 / 日志跟踪 / 配置修改命令清单
set -euo pipefail
INVENTORY="${INVENTORY:-./inventory}"
PLAYBOOK="playbook.yml"
LIMIT="${LIMIT:-target}"

start()   { ansible-playbook -i "$INVENTORY" "$PLAYBOOK" -l "$LIMIT" --tags start; }
stop()    { ansible-playbook -i "$INVENTORY" "$PLAYBOOK" -l "$LIMIT" --tags stop; }
reload()  { ansible-playbook -i "$INVENTORY" "$PLAYBOOK" -l "$LIMIT" --tags config; }
check()   { ansible-playbook -i "$INVENTORY" "$PLAYBOOK" --syntax-check && ansible-playbook -i "$INVENTORY" "$PLAYBOOK" --check; }
logs()    { ansible -i "$INVENTORY" "$LIMIT" -m command -a 'tail -n 100 {{ nginx_log_dir }}/error.log'; }

# 系统侧直连命令（仅授权主机）
systemctl start %s
systemctl stop %s
systemctl reload %s
nginx -t
tail -f %s/access.log %s/error.log

case "${1:-check}" in
  start|stop|reload|check|logs) "$1" ;;
  *) echo "usage: $0 {start|stop|reload|check|logs}" >&2; exit 2 ;;
esac
`, "nginx", "nginx", "nginx", "/var/log/nginx", "/var/log/nginx")

	portsDoc := fmt.Sprintf(`# 端口、路径与制品清单

| 项 | 值 |
|---|---|
| 服务 | %s %s |
| 目标服务器 | %s |
| 部署形态 | %s（直接部署到服务器） |
| 架构 | %s |
| 适配 OS | %s |
| 开放端口 | %s |
| 安装配置路径 | /etc/nginx/nginx.conf；/etc/nginx/conf.d/ |
| 静态根目录 | /var/www/html |
| 日志路径 | /var/log/nginx/access.log、/var/log/nginx/error.log |
| 证书路径 | /etc/nginx/certs/server.crt、server.key（SSL 启用时） |
| 制品来源策略 | %s（%s） |
| 优先仓库制品 | %s |
| 制品校验 | 见 roles/nginx/defaults/main.yml 的 nginx_package_sha256 |

## 人工核对清单
- [ ] 版本已锁定为 %s（非 latest）
- [ ] 端口 %s 在目标机未被占用
- [ ] 若走 local_repo，制品 sha256 与软件仓库 catalog.json 一致；否则由 yum/dnf 自动解析依赖
- [ ] SSL 证书路径已按现场双模式（平台加密托管 / 手工放置）核对
- [ ] SSH 账号密码仅在执行时内存传递，未写入对话、剧本、部署包或审计
`, name, s.Version, s.Target, s.Mode, arch, osName, portStr, source, d.Reason, pkgRepoBase+"/"+pkgName,
		s.Version, portStr)

	return Artifacts{Files: map[string]string{
		"playbook.yml":                        playbook,
		"roles/nginx/defaults/main.yml":       defaults,
		"roles/nginx/templates/nginx.conf.j2": conf,
		"commands.sh":                         commands,
		"ports-and-paths.md":                  portsDoc,
	}}
}

func boolYAML(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
func lastPort(p []int) int {
	if len(p) == 0 {
		return 80
	}
	return p[len(p)-1]
}
func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
func staticBlock(enabled bool) string {
	if !enabled {
		return ""
	}
	return `        root   {{ nginx_static_root }};
        index  index.html index.htm;
        location / {
            try_files $uri $uri/ =404;
        }
`
}
func proxyBlock(enabled bool) string {
	if !enabled {
		return ""
	}
	return `        location /api/ {
            proxy_pass http://{{ nginx_upstream }};
            proxy_set_header Host $host;
            proxy_set_header X-Real-IP $remote_addr;
        }
`
}
func sslServerBlock(enabled bool) string {
	if !enabled {
		return ""
	}
	return `
    server {
        listen       {{ nginx_ssl_port }} ssl;
        server_name  _;
        ssl_certificate     {{ nginx_cert_path }};
        ssl_certificate_key {{ nginx_key_path }};
        ssl_protocols       TLSv1.2 TLSv1.3;
        access_log  {{ nginx_log_dir }}/access.log  main;
        location / {
            root   {{ nginx_static_root }};
            index  index.html index.htm;
        }
    }
`
}
