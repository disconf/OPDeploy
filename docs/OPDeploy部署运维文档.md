# OPDeploy 部署运维文档

> 通用 Linux 服务部署实施平台（自定义模板 + AI 驱动的通用 Linux 部署实施）
> 当前线上版本：`v4.1-CUSTOM`（v4.7，含「从产物工作区导入服务档案」）
> 文档日期：2026-12-31　｜　适用：笔记本单机 / 现场实施服务器（离线或半离线）

---

## 1. 架构与端口

四个 Docker Compose 服务，全部由 `/opt/opdeploy/compose.yaml` 编排：

| 容器 | 镜像 | 作用 | 对外端口 |
|---|---|---|---|
| `opdeploy-web-1` | `nginx:1.27-alpine` | 统一入口：前端静态页、API 反代、静态制品仓、TLS 入口 | `8080`(HTTP Web/API)、`8081`(静态仓)、`8443`(HTTPS) |
| `opdeploy-api-1` | 本地构建 `opdeploy-api` | Go/Gin 后端 + 内置 Ansible Core 2.14、sshpass、skopeo、python3 | 仅容器网络 `8080` |
| `opdeploy-mysql-1` | `mariadb:10.11` | 业务库 `opdeploy`（GORM AutoMigrate） | 仅容器网络 `3306` |
| `opdeploy-registry-1` | `registry:2` | OCI 镜像仓库，Nginx `/v2/` 反代，bcrypt htpasswd 鉴权 | 仅容器网络 `5000` |

数据卷：`mysql_data`（数据库）、`registry_data`（镜像层）。
API 容器以 `uid=10001(opdeploy)` 非 root 运行；可写挂载 `repo/`、`deploy/`、`certs/` 必须归属该 uid。

关键路径（宿主机 `/opt/opdeploy`）：

```
/opt/opdeploy/
├── compose.yaml              # 四服务编排
├── Dockerfile                # api 两阶段构建（golang:1.25 → debian:bookworm-slim）
├── bootstrap.sh              # 一键初始化：目录权限、自签证书、htpasswd、拉起
├── .env                      # 实际配置（不入库、不提交）
├── .env.example              # 配置模板与说明
├── backend/                  # Go 源码（构建时 COPY 进镜像）
├── frontend/dist/            # Vue 3 构建产物，nginx 直接挂载只读
├── nginx/conf.d/opdeploy.conf
├── certs/                    # server.crt / server.key（TLS）
├── registry/auth/htpasswd    # registry:2 的 bcrypt 凭据
├── repo/                     # 静态制品仓 rpm/deb/tar.gz、离线镜像、work 临时目录
└── deploy/                   # Ansible 执行工作目录
```

对外地址（以平台机 IP `172.28.68.53` 为例）：

| 地址 | 用途 |
|---|---|
| `http://<IP>:8080/` | 平台 Web 与 `/api/v1/*` |
| `http://<IP>:8081/` | 静态软件仓库（AI 生成 playbook 时注入 `REPO_BASE_URL`） |
| `https://<IP>:8443/v2/` | OCI Registry（账号 `opdeploy`，密码为 `REGISTRY_PASSWORD`） |

---

## 2. 前置条件

| 项 | 要求 | 说明 |
|---|---|---|
| CPU | x86-64-v1 及以上即可 | 现场老 CPU 不支持 x86-64-v2，**不能用官方 mysql:8**，故用 `mariadb:10.11` |
| 内存 | ≥ 4 GB，建议 8 GB | mysql 限 512 MB；API 生成/执行时内存开销较大 |
| 磁盘 | ≥ 20 GB 可用 | 制品仓 + 镜像层 + 数据库 |
| OS | Linux（CentOS 7/8、Ubuntu 20.04+）或 WSL2 | 需 Docker 20.10+ 与 Compose v2 |
| 网络 | 控制端 → 目标机 SSH 22 可达 | 目标机无需访问公网；离线场景由平台静态仓供给制品 |
| 工具 | `docker`、`docker compose`、`openssl` | 控制端不需要预装 Ansible（已打入 api 镜像） |

镜像构建期需访问 `goproxy.cn` 与 Debian apt 源；国内环境可设 `APT_MIRROR=mirrors.aliyun.com`。

---

## 3. 首次部署

### 3.1 上传安装包

在笔记本（本地）执行，将 `opdeploy/` 整目录上传到控制端：

```bash
scp -r opdeploy root@<平台机IP>:/opt/
```

Windows 无 sshpass 时可用 Python `paramiko` 走 `exec_command('cat > <path>') + stdin` 上传；
**注意**：部分环境下该机 SFTP 子系统与 exec 会话看到的文件系统不一致（`/opt` 为空），不要依赖 `sftp.put`。

### 3.2 配置 `.env`

```bash
cd /opt/opdeploy
cp .env.example .env
vi .env
```

| 变量 | 必填 | 说明 |
|---|---|---|
| `MYSQL_ROOT_PASSWORD` | 是 | MariaDB root 密码，compose 强制校验 |
| `VAULT_MASTER_KEY` | 是 | 加密 LLM API Key 的主密钥（AES-GCM），**更换后已存 Key 失效** |
| `REGISTRY_PASSWORD` | 是 | registry htpasswd 密码，生成时账号固定 `opdeploy` |
| `OPDEPLOY_TOKEN` | 否 | 留空则不启用接口鉴权（内网实施场景） |
| `LLM_BASE_URL` | 否 | OpenAI 兼容地址，如 `https://api.deepseek.com`；也可在「平台设置」在线配置 |
| `LLM_API_KEY` | 否 | 初始 API Key；在线配置后加密入库 |
| `LLM_MODEL` / `LLM_DIAG_MODEL` | 否 | 生成模型 / 诊断模型，默认 `deepseek-chat` |
| `LLM_MODE` | 否 | `single` / `dual` |
| `OPDEPLOY_LLM_TIMEOUT_SEC` | 否 | 长生成 HTTP 超时，默认 300；旧版写死 180 易截断 |
| `OPDEPLOY_LLM_RETRIES` | 否 | 空响应/半截 JSON/5xx/429 重试次数，默认 2 |
| `OPDEPLOY_LLM_MAX_TOKENS` | 否 | 0 = 不下发 |
| `OPDEPLOY_LLM_JSON_MODE` | 否 | 1 = 下发 `response_format=json_object`（仅兼容服务可开） |
| `REPO_BASE_URL` | 建议 | 目标机可访问的静态仓地址，**勿用 127.0.0.1**；如 `http://172.28.68.53:8081` |
| `OPDEPLOY_PUBLIC_HOST` | 否 | `REPO_BASE_URL` 仍为环回时，用平台对外 IP 自动推导 |
| `APT_MIRROR` | 否 | 国内设 `mirrors.aliyun.com` 加速构建 |

### 3.3 初始化并启动

```bash
cd /opt/opdeploy
chmod +x bootstrap.sh
./bootstrap.sh
```

`bootstrap.sh` 依次完成：
1. `chown -R 10001:10001 repo deploy`、`chown 10001:10001 certs`（否则执行部署报 `mkdir /repo/work: permission denied`）；
2. 缺证书时用 `openssl` 生成自签证书（SAN 含本机 IP，生产请替换正式证书）；
3. 缺 htpasswd 时用 `htpasswd -Bbn` 或 `httpd:2.4-alpine` 生成 **bcrypt** 哈希（registry:2 不接受 apr1）；
4. 校验必填变量后 `docker compose up -d --build`。

### 3.4 验收

```bash
docker compose ps                       # 4 个容器，mysql 为 healthy
curl -s http://127.0.0.1:8080/api/v1/health
# {"db":"mysql","llm":true,"status":"ok","version":"v4.1-CUSTOM"}
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/       # 200
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8081/       # 200
curl -s http://127.0.0.1:8080/api/v1/repo/facts     # 真实制品清单（base_url/url/sha256/install_cmd）
curl -s http://127.0.0.1:8080/api/v1/services       # 服务档案（CMDB）
```

`health.llm=true` 表示大模型已配置；未配置时前端「对话实施台」会明确提示去「平台设置」填写，不会静默无回复。

---

## 4. 升级与回滚

代码更新只需同步**变更文件**到 `/opt/opdeploy` 对应路径，然后重建 api 容器：

```bash
# 先备份
cp -a /opt/opdeploy/backend /opt/opdeploy/backend.bak-$(date +%Y%m%d-%H%M)
cp -a /opt/opdeploy/frontend/dist /opt/opdeploy/frontend/dist.bak-$(date +%Y%m%d-%H%M)

# 同步 backend/internal/... 与 frontend/dist/ 后
cd /opt/opdeploy
docker compose build api && docker compose up -d api
docker compose ps
curl -s http://127.0.0.1:8080/api/v1/health
```

前端是 nginx 只读挂载 `frontend/dist`，上传新 `index.html` 与 `assets/` 后**刷新浏览器**即可生效，无需重启容器。
数据库结构由 GORM `AutoMigrate` 自动加列，升级无需手工 SQL。

回滚：停止新容器 → 用备份目录覆盖 → `docker compose build api && docker compose up -d api`。
数据库如需回滚，用 `docker exec opdeploy-mysql-1 mariadb-dump` 备份后恢复。

---

## 5. 安全设计（运维须知）

- **SSH 凭据**：目标机用户名/密码或私钥只在请求内存与 Ansible 进程环境变量中出现，不落盘、不进日志、不进对话、不进部署包；inventory 使用 `ansible_password={{ lookup('env','OPDEPLOY_SSH_PASSWORD') }}`，部署包内会剔除 `inventory`。
- **LLM API Key**：用 `VAULT_MASTER_KEY` AES-GCM 加密后入库，接口不回传明文。
- **门禁 G1~G7**：禁 `latest`、禁 `0.0.0.0` 裸监听、架构断言、存活性/回滚点、明文凭据、语法与一致性预检、破坏性操作管控（卸载/`rm -rf`/`state: absent`/`kill` 等）。G7 默认拦截，只有用户勾选「允许清理」才放行。
- **服务启停命令**：单条服务管理命令白名单，禁 shell 元字符与危险词，经 Ansible `command:` 模块执行（不经 shell），每次操作都要重新输入 SSH 凭据。
- **异步执行**：`POST /deploy/async` 用 `context.Background()` + 默认 2h 超时，前端断开不会终止远程任务；Nginx `proxy_read_timeout 3600s`、`proxy_buffering off`。

---

## 6. 常见故障排查

| 现象 | 根因 | 处理 |
|---|---|---|
| `mkdir /repo/work: permission denied` | 挂载目录属主不是 uid 10001 | 执行 `bootstrap.sh` 或 `chown -R 10001:10001 repo deploy` |
| `mysql:8` 启动即退出 | CPU 不支持 x86-64-v2 | compose 已固定 `mariadb:10.11` |
| registry 401 / htpasswd 无效 | 用了 apr1 哈希 | 用 `htpasswd -Bbn opdeploy <pwd>` 生成 bcrypt |
| `LLM 响应解析失败: unexpected end of JSON input` | HTTP 200 但空/半截 body（长生成贴 180s 超时） | 已改 300s 超时 + 2 次重试；可调 `OPDEPLOY_LLM_TIMEOUT_SEC/RETRIES/MAX_TOKENS/JSON_MODE` |
| 前端断开后远程任务被杀 | 早期用 `g.Request.Context()` + `CommandContext` | 已改异步后台执行；`POST /tasks/:id/cancel` 可取消，日志轮询 `/tasks/:id/logs` |
| 环境探测告警与 PLAY RECAP 矛盾 | 探测 JSON marker 被转义、布尔零值误判 | 已用 `FactsParsed` + `parseEscapedMarker`，仅解析成功才采信告警 |
| AI 编造 `http://172.28.68.1/opdeploy-repo` / `createrepo` | 缺真实仓库事实 | `/repo/facts` 注入真实 `base_url/url/sha256/install_cmd`，preflight 回灌自愈 |
| 执行部署报「上次环境采集未通过」但 RECAP `failed=0` | 旧逻辑误判连通性 | 已修 RECAP 判定与 `looksLikeConnectivityError` |
| 任务 `rc=0` 但 `probe_ok=false`，服务列表为空 | 业务探针未通过，不触发 `commitSuccess` 自动入库 | 修探针/healthz 断言；或用「从产物工作区导入」手工登记档案，再点「状态」核验 |
| 目标机访问不到 `:8081` | `REPO_BASE_URL` 写成 127.0.0.1 | 改为平台对外 IP，或设 `OPDEPLOY_PUBLIC_HOST` |

---

## 7. 运维命令速查

```bash
# 日志
docker compose logs -f api
docker compose logs -f web

# 容器内检查 Ansible / 网络
docker exec opdeploy-api-1 ansible --version
docker exec opdeploy-api-1 curl -sI http://172.28.68.53:8081/

# 数据库
docker exec -it opdeploy-mysql-1 mariadb -uroot -p"$MYSQL_ROOT_PASSWORD" opdeploy \
  -e "select instance_id,name,version,target,status,start_cmd from services;"

# 常用 API
GET  /api/v1/health                         # 健康检查
GET  /api/v1/repo/facts                     # 真实制品事实
GET  /api/v1/services                       # CMDB 服务档案
POST /api/v1/services/import                # 从产物工作区导入档案
POST /api/v1/services/:id/action            # 启停/状态（需 ssh 凭据）
GET  /api/v1/tasks/:id/logs                 # 异步任务日志
POST /api/v1/deploy/async                   # 异步执行部署
POST /api/v1/tasks/:id/cancel               # 取消任务
GET  /api/v1/audit                          # 审计日志
```

---

## 8. 已知限制

- 离线隔离网段（目标机无法访问控制端 `:8081`）需补「控制端经 SSH `copy/unarchive` 推制品」的执行通道。
- CMDB 启停命令必须是单条服务管理命令，复杂前置脚本要在「详情 / 档案」里补录。
- 服务状态靠 `status` 命令输出推断，非常驻监控；导入的档案默认「待核验」，点「状态」后更新为「运行中 / 已停止」。
- 存量服务若缺命令字段，在档案弹窗点「从部署包重新提取」。
