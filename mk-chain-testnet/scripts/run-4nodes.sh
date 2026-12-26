#!/bin/bash
# 本机一键起 4 个验证者节点（多进程 TCP 联网，2 秒/块）
# 用法: ./scripts/run-4nodes.sh [数据目录，默认 ./testnet-data]
# 首次运行自动生成创世与密钥；再次运行复用已有数据（高度不回退）。
# Ctrl+C 停止全部节点。日志在 <数据目录>/logs/valN.log
set -e
cd "$(dirname "$0")/.."
export PATH="$HOME/workspace/tools/go/bin:$PATH"
DATA="${1:-./testnet-data}"
mkdir -p "$DATA/logs" bin
go build -o bin/mapkd ./cmd/mapkd
if [ ! -f "$DATA/genesis.json" ]; then
  ./bin/mapkd init-testnet --out "$DATA" --validators 4
fi
PORTS=(26656 26657 26658 26659)
APIS=(27656 27657 27658 27659)
PIDS=()
cleanup() { echo "停止全部节点..."; kill "${PIDS[@]}" 2>/dev/null || true; }
trap cleanup EXIT INT TERM
for i in 0 1 2 3; do
  PEERS=""
  for j in 0 1 2 3; do
    if [ "$j" != "$i" ]; then PEERS="${PEERS:+$PEERS,}127.0.0.1:${PORTS[$j]}"; fi
  done
  ./bin/mapkd node --genesis "$DATA/genesis.json" --key "$DATA/keys/val$((i+1)).json" \
    --listen "0.0.0.0:${PORTS[$i]}" --peers "$PEERS" \
    --data "$DATA/val$((i+1))" --api "127.0.0.1:${APIS[$i]}" \
    >> "$DATA/logs/val$((i+1)).log" 2>&1 &
  PIDS+=($!)
  echo "val$((i+1)) 已启动 pid=$! p2p=${PORTS[$i]} api=${APIS[$i]}"
done
echo "4 节点运行中。查看状态: ./bin/mapkd status --node http://127.0.0.1:27656"
echo "转账示例: ./bin/mapkd send --key $DATA/keys/team.json --to <地址> --amount-mk 1 --node http://127.0.0.1:27656"
echo "日志: tail -f $DATA/logs/val1.log   Ctrl+C 停止"
wait
