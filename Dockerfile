# 构建阶段：静态编译零依赖 Go 二进制
FROM golang:1.22-alpine AS builder
WORKDIR /app
COPY go.mod main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o min-notify .

# 运行阶段：极简 Alpine，包含根证书与时区数据，非 root 运行
FROM alpine:3.21
WORKDIR /app

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -u 1000 app \
    && mkdir -p /app/data \
    && chown -R app:app /app

COPY --from=builder --chown=app:app /app/min-notify ./min-notify
COPY --chown=app:app static ./static

USER app
VOLUME ["/app/data"]
EXPOSE 5001

ENTRYPOINT ["./min-notify"]
