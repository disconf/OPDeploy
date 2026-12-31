# 控制端 API 镜像（Linux amd64 / arm64 通用，CGO 关闭，内置 Ansible 与 skopeo）
FROM golang:1.25-bookworm AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ENV GOPROXY=https://goproxy.cn,direct
WORKDIR /src
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/opdeploy ./cmd/server

FROM debian:bookworm-slim
ARG APT_MIRROR=deb.debian.org
RUN if [ "${APT_MIRROR}" != "deb.debian.org" ]; then \
      sed -i "s|deb.debian.org|${APT_MIRROR}|g; s|security.debian.org|${APT_MIRROR}|g" /etc/apt/sources.list.d/debian.sources; \
    fi \
    && apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl openssh-client sshpass ansible-core skopeo python3 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd -m -u 10001 opdeploy
COPY --from=build /out/opdeploy /usr/local/bin/opdeploy
USER opdeploy
WORKDIR /home/opdeploy
EXPOSE 8080
ENTRYPOINT ["opdeploy"]
