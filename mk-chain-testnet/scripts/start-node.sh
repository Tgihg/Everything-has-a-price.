#!/bin/bash
# 启动模拟节点：默认 2 秒/块出 5 个块；传 fast 跳过等待
# 例: ./scripts/start-node.sh 10 fast
set -e
cd "$(dirname "$0")/.."
export PATH="$HOME/workspace/tools/go/bin:$PATH"
go run ./cmd/mapkd run "${1:-5}" "${2:-}"
