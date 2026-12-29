#!/bin/sh
# Altare Sandbox 节点守护脚本：崩溃自动拉起，日志滚动保留。
# 用法（在 Sandbox 里）：
#   1. 把 mapkd、genesis.json、key.json（权限 600）放到 ~/mk-node/
#   2. 改下面 PEERS / P2P_PORT 为实际值（P2P_PORT 用控制台分配的端口）
#   3. tmux new -s mk './run-node.sh'   # 或 nohup ./run-node.sh &
# 同一验证者密钥只能在一个节点运行：迁移前先停旧节点并确认进程退出，
# 双开会同高度同轮次双签，被罚 5% 质押并除名。
set -u
cd "$(dirname "$0")"

PEERS="${PEERS:-<peer1-host:port>,<peer2-host:port>}"   # TODO 改成真实对端
P2P_PORT="${P2P_PORT:-${SERVER_PORT:-26656}}"           # Altare 分配端口在 $SERVER_PORT
PRUNE_KEEP_BLOCKS="${PRUNE_KEEP_BLOCKS:-100000}"        # Altare 15GB 盘默认窗口
API_ADDR="${API_ADDR:-127.0.0.1:27656}"                 # API 默认不公开

mkdir -p data logs
while true; do
  echo "[$(date '+%F %T')] 启动 mapkd listen=0.0.0.0:$P2P_PORT prune_keep=$PRUNE_KEEP_BLOCKS" >> logs/node.log
  ./mapkd node \
    --genesis genesis.json \
    --key key.json \
    --listen "0.0.0.0:$P2P_PORT" \
    --peers "$PEERS" \
    --data data \
    --api "$API_ADDR" \
    --prune-keep-blocks "$PRUNE_KEEP_BLOCKS" \
    >> logs/node.log 2>&1
  echo "[$(date '+%F %T')] mapkd 退出 code=$?，5 秒后重启" >> logs/node.log
  # 日志超过 50MB 轮转一份
  if [ "$(stat -c%s logs/node.log 2>/dev/null || echo 0)" -gt 52428800 ]; then
    mv logs/node.log logs/node.log.1
  fi
  sleep 5
done
