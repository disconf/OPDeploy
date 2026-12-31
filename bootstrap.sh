#!/usr/bin/env bash
# OPDeploy 笔记本一键启动包（Linux / WSL2 控制端）
set -euo pipefail
cd "$(dirname "$0")"

# 从 .env 读取变量（若存在）
set -a
[ -f .env ] && . ./.env
set +a

mkdir -p certs registry/auth repo deploy

# API 容器以 uid=10001(opdeploy) 运行：可写挂载目录必须归属该 uid，
# 否则执行部署时会在 /repo/work、/certs 下报 permission denied。
# 只授权运行时目录，不改动 registry/auth 与 TLS 私钥的 root 权限。
chown -R 10001:10001 repo deploy
chown 10001:10001 certs

# 1) 未放置证书时自动生成现场自签证书（生产请替换为正式证书）
if [ ! -f certs/server.crt ] || [ ! -f certs/server.key ]; then
  HOST_IP="$(hostname -I 2>/dev/null | awk '{print $1}' || true)"
  SAN="DNS:opdeploy-local,DNS:localhost,IP:127.0.0.1"
  [ -n "${HOST_IP}" ] && SAN="${SAN},IP:${HOST_IP}"
  openssl req -x509 -newkey rsa:2048 -nodes \
    -keyout certs/server.key -out certs/server.crt -days 365 \
    -subj "/CN=opdeploy-local" -addext "subjectAltName=${SAN}" 2>/dev/null
  echo "[bootstrap] 已生成自签 TLS 证书（SAN: ${SAN}）"
fi

# 2) 未配置镜像仓库鉴权时生成 htpasswd（账号 opdeploy，密码由 REGISTRY_PASSWORD 指定）
if [ ! -f registry/auth/htpasswd ]; then
  : "${REGISTRY_PASSWORD:?请设置 REGISTRY_PASSWORD}"
  if command -v htpasswd >/dev/null 2>&1; then
    htpasswd -Bbn opdeploy "${REGISTRY_PASSWORD}" > registry/auth/htpasswd
  else
    # registry:2 仅接受 bcrypt 哈希，apr1 会被拒绝；用 httpd 镜像生成
    docker run --rm --entrypoint htpasswd httpd:2.4-alpine -Bbn opdeploy "${REGISTRY_PASSWORD}" > registry/auth/htpasswd
  fi
  echo "[bootstrap] 已生成 registry htpasswd（账号 opdeploy，bcrypt）"
fi

# 3) 环境变量检查
: "${MYSQL_ROOT_PASSWORD:?请设置 MYSQL_ROOT_PASSWORD}"
: "${VAULT_MASTER_KEY:?请设置 VAULT_MASTER_KEY}"

# 4) 前端已构建则直接起整套服务
docker compose up -d --build
echo "[bootstrap] OPDeploy 已启动：Web http://127.0.0.1:8080 | 仓库 http://127.0.0.1:8081 | Registry https://127.0.0.1:8443"
