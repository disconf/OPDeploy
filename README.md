# OPDeploy

> 装在笔记本上、能带去客户现场使用的**通用 Linux 服务部署实施平台**（Ansible 控制台 + AI 生成 + 小 CMDB）。

用自然语言描述需求，AI 依据**目标机真实环境**生成或修改 Ansible 产物，人工确认后执行；成功后自动打包归档并登记服务档案。规则都已经定义好了——把资深运维的判断标准固化成不可绕过的约束，让初中级运维也能交付可复现、可回滚、可审计的部署。

![对话实施台与产物工作区](docs/screenshots/01-chat.png)

## 它帮谁解决什么问题

| 谁 | 原来的问题 | 现在 |
|---|---|---|
| 实施 / 交付运维 | 每家客户、每个系统版本重复一遍装服务流程 | 采集 → 生成 → 确认 → 执行 → 归档，一条链路 |
| 离线 / 异构环境工程师 | 目标机无公网出口，包、镜像、源全靠手工 | 软件仓库 + 本地 Registry + 真实制品 URL 自动注入 |
| 技术负责人 | 「只有老工程师才知道」的规范落不下来 | G1~G7 门禁 + 状态机 + 审计，平台强制执行 |
| 初中级运维 | 不知道该看什么、该防什么，容易出事故 | 流程即规范，少踩本不该再踩一遍的坑 |

## 核心能力

- **左产物、右对话**：产物工作区可手改 playbook / 配置 / 脚本 / 参数，对话里让 AI 生成或局部修改；按服务隔离，工作区仅手动删除。
- **只读环境采集**：OS、架构、包管理器、Python、systemd、SELinux、已装服务、yum 源、仓库可达性、公网出口、端口占用、磁盘内存，作为事实注入生成上下文。
- **自定义模板 + AI 生成 / 修改**：不做预定义服务模板库；模板骨架由平台给，内容由现场决定。生成后有语法 / handler / role / 占位地址预检与失败补丁自愈。
- **软件仓库**：手动上传 rpm、deb、tar.gz，或 URL 拉取；带名称、版本、架构、sha256 与真实下载地址。
- **应用部署包**：部署成功自动打包，生成 manifest 与 sha256，可复用、可交付。
- **LLM 在线配置**：OpenAI 兼容（DeepSeek / Ollama 等），API Key 加密存储，超时 / 重试 / max_tokens 可调。
- **应用服务列表 = 小 CMDB**：服务名、版本、IP、端口、安装 / 配置 / 日志路径、启停命令；启停需每次输入 SSH 凭据，命令白名单 + 审计 + 状态落库；支持「从产物工作区导入」（只登记，不碰目标机）。
- **异步执行与实时日志**：长任务后台跑，前端轮询日志、可主动取消；页面断连不会杀掉远端 Ansible。

## 架构与端口

| 端口 | 服务 |
|---|---|
| 8080 | Web 前端 / 后端 API（Nginx 反代） |
| 8081 | 静态软件仓库 |
| 8443 | 镜像仓库 registry:2 |

四个容器：`api`（Go + Ansible Core + skopeo）、`web`（nginx:1.27-alpine）、`mysql`（MariaDB 10.11）、`registry`（registry:2）。
`api` 以 uid=10001 运行，可写挂载目录必须归属该 uid。

> 现场老 CPU 仅支持 x86-64-v1，官方 `mysql:8.0` 需要 x86-64-v2，因此选用 MariaDB 10.11（MySQL 兼容 LTS）。

## 快速开始

```bash
# 1. 配置环境变量
cp .env.example .env
#    必填：MYSQL_ROOT_PASSWORD、VAULT_MASTER_KEY、REGISTRY_PASSWORD
#    可选：LLM_BASE_URL、LLM_API_KEY、LLM_MODEL、REPO_BASE_URL 等

# 2. 一键启动（生成自签证书 / bcrypt htpasswd / 修正目录权限 / 构建并启动）
./bootstrap.sh

# 3. 打开
#    Web     http://127.0.0.1:8080
#    仓库    http://127.0.0.1:8081
#    Registry https://127.0.0.1:8443
```

前端产物 `frontend/dist/` 已随仓库提供；如需改前端源码：

```bash
cd frontend && npm ci && npm run build
cd .. && docker compose up -d --build
```

完整部署、升级回滚与故障排查见 [docs/OPDeploy部署运维文档.md](docs/OPDeploy部署运维文档.md)，带截图的操作说明见 [docs/OPDeploy使用说明.html](docs/OPDeploy使用说明.html)。

## 目录结构

```
.
├── Dockerfile            # 后端镜像（Go 1.25 构建 + ansible-core / skopeo / sshpass）
├── compose.yaml          # api / web / mysql / registry
├── bootstrap.sh          # 笔记本一键启动
├── .env.example          # 环境变量模板（全为占位值）
├── nginx/conf.d/         # 反代、静态仓库、Registry、超时与缓冲配置
├── backend/              # Go + Gin + GORM
│   ├── internal/agent    # 槽位与需求解析
│   ├── internal/ai       # 生成 prompt 与事实注入
│   ├── internal/probe    # 只读环境采集
│   ├── internal/gate     # G1~G7 门禁与预检
│   ├── internal/core     # 工作区、生成、部署、仓库、CMDB
│   ├── internal/api      # HTTP 路由
│   └── internal/llm      # OpenAI 兼容客户端与重试
├── frontend/             # Vue 3 + Vite + TS + Element Plus
├── platform.html         # 早期设计原型
└── docs/                 # 部署运维文档、使用说明、界面截图
```

## 安全设计

- **凭据不落盘**：SSH 账号密码只存在于请求内存与进程环境变量，不写入磁盘 / 日志 / 对话 / 部署包；inventory 用 `ansible_password={{ lookup('env', 'OPDEPLOY_SSH_PASSWORD') }}`。
- **API Key 加密**：`VAULT_MASTER_KEY` 做 AES-GCM 加密存储。
- **G7 破坏性操作门禁**：卸载、`rpm -e`、`state: absent`、`pkill`、`systemctl disable/mask`、`rm -rf` 默认拦截；要清理必须显式勾选 `allow_cleanup` 授权，AI 不能自作主张。
- **状态机与审计**：`DRAFT → GENERATED → GATE_PASSED → CONFIRMED → RUNNING → VERIFYING → SUCCESS / FAILED / ROLLED_BACK`，每步有人工确认位，服务操作写 `service.<action>` 审计。
- **命令白名单**：小 CMDB 的启停动作经白名单校验后由 Ansible `command:` 模块执行。

## 已验证的一次落地

nginx 1.30.0 源码编译部署：AI 生成约 155~176 秒，产物使用软件仓库真实地址、sha256 一致、无占位 URL、无 `createrepo` 幻觉、无破坏性操作；部署后点「状态」真实 SSH 到目标机返回 `Active: active (running)`，CMDB 状态自动更新为「运行中」。

## 已知限制

- 离线隔离网段下，仍需补「控制端经 SSH `copy/unarchive` 推制品」的通用能力。
- 小 CMDB 的命令必须是单条服务管理命令；状态靠按需执行 `status` 输出推断，非常驻监控。
- 「执行部署」自动入库要求 `rc=0` 且业务探针通过；探针未过时可走「从产物工作区导入」手动登记。
