FROM golang:1.24-alpine AS builder

WORKDIR /src

# 仅拷贝依赖描述文件，利用 Docker 缓存
COPY backend/go.mod backend/go.sum ./
RUN go mod download

# 拷贝完整源码并编译
COPY backend/ .
RUN CGO_ENABLED=0 go build -o /out/server ./cmd/server

FROM alpine:latest

# 代理需要验证服务器 WSS 与 RSS 源站的 HTTPS 证书。
RUN apk add --no-cache ca-certificates

COPY --from=builder /out/server /usr/local/bin/esp32-rss-server

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/esp32-rss-server"]
CMD ["--config", "/app/config.yaml", "--image-dir", "/app/data/images"]