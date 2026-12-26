#!/bin/bash
# 初始化 4 验证者测试网创世与密钥到 ./testnet-data（已存在则跳过生成见 run-4nodes.sh）
set -e
cd "$(dirname "$0")/.."
export PATH="$HOME/workspace/tools/go/bin:$PATH"
mkdir -p bin
go build -o bin/mapkd ./cmd/mapkd
./bin/mapkd init-testnet --out "${1:-./testnet-data}" --validators "${2:-4}"
