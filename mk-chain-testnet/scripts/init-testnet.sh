#!/bin/bash
# 初始化测试网创世配置
set -e
cd "$(dirname "$0")/.."
export PATH="$HOME/workspace/tools/go/bin:$PATH"
go run ./cmd/mapkd init
