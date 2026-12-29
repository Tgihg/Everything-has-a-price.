# Railway 部署镜像：在仓库根目录构建，Dockerfile 路径设为 deploy/railway/Dockerfile
# 密钥绝不进镜像：由 entrypoint.sh 从 Railway Secret 变量写入挂载卷。
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/mapkd ./cmd/mapkd

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=build /out/mapkd /usr/local/bin/mapkd
COPY deploy/railway/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
# 数据卷挂载点（Railway Volume 挂到 /data，Free 档 0.5GB）
VOLUME ["/data"]
ENTRYPOINT ["/entrypoint.sh"]
