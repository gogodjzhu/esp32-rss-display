FROM golang:1.24-alpine AS builder

WORKDIR /src

# 仅拷贝依赖描述文件，利用 Docker 缓存
COPY backend/go.mod backend/go.sum ./
RUN go mod download

# CI 使用 Makefile 生成版本；直接构建镜像时默认为开发版。
ARG VERSION=dev
ARG REVISION=unknown

COPY backend/ .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-X github.com/esp32-rss-display/backend/internal/buildinfo.Version=${VERSION} -X github.com/esp32-rss-display/backend/internal/buildinfo.Revision=${REVISION}" \
    -o /out/server ./cmd/server

FROM alpine:latest

# 代理需要验证服务器 WSS 与 RSS 源站的 HTTPS 证书。
RUN apk add --no-cache ca-certificates

COPY --from=builder /out/server /usr/local/bin/esp32-rss-server

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/esp32-rss-server"]
CMD ["--config", "/app/config.yaml", "--image-dir", "/app/data/images"]