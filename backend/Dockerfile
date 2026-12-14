# 使用官方 Golang 镜像作为构建环境
FROM golang:1.22.1-alpine3.19 AS builder

# 设置工作目录
WORKDIR /app

# 复制 go mod 和 sum 文件
COPY go.* ./

# 下载依赖
ENV GOPROXY=https://goproxy.cn,direct
RUN go mod download

# 复制源代码和配置文件
COPY . .

# 构建应用
RUN CGO_ENABLED=0 GOOS=linux go build -o main .

# 使用特定版本的 alpine 作为运行环境
FROM alpine:3.19

WORKDIR /app

# 使用非 root 用户运行后端服务，降低容器被突破后的权限面
RUN addgroup -S appgroup && adduser -S -G appgroup -H appuser

# 只复制二进制文件：镜像中不包含 .env
# 非敏感默认配置来自下方 ENV，敏感凭据（REDIS_PASSWORD）通过运行时环境变量注入
COPY --from=builder /app/main .
RUN chown appuser:appgroup /app/main

ENV GIN_MODE=release \
    REDIS_HOST=redis \
    REDIS_PORT=6379 \
    REDIS_PASSWORD= \
    REDIS_DB=0 \
    PORT=8080

# 容器内不读取 .env（config.Init 依据此开关判断），配置只能来自环境变量
ENV LOAD_DOTENV=false

USER appuser

# 暴露端口（如需改端口，改上面的 PORT 与这里、以及前端 BACKEND_PORT 保持一致）
EXPOSE 8080

# 运行应用
CMD ["./main"]
