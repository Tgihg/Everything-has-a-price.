#!/bin/sh
# Railway 节点入口。必填变量（在 Railway 控制台 Variables 里设置）：
#   PEERS              对端 P2P 地址，逗号分隔，如 host1:26656,host2:26656
#   KEY_JSON           本节点密钥文件内容（Secret，绝不提交到仓库/聊天）
#   GENESIS_JSON_B64   genesis.json 的 base64（创世是公开数据，可用普通变量）
# 可选变量：
#   LISTEN_PORT        P2P 内部端口，默认 26656（TCP Proxy 指向它）
#   PRUNE_KEEP_BLOCKS  修剪窗口，默认 5000（0.5GB 卷约可跑两周，见部署文档）
#   API_ADDR           默认 127.0.0.1:27656 不公开；公开 RPC 才改 0.0.0.0:$PORT
set -eu
mkdir -p /data
if [ ! -f /data/genesis.json ]; then
  : "${GENESIS_JSON_B64:?GENESIS_JSON_B64 required on first boot}"
  printf '%s' "$GENESIS_JSON_B64" | base64 -d > /data/genesis.json
fi
if [ ! -f /data/key.json ]; then
  : "${KEY_JSON:?KEY_JSON secret required on first boot}"
  umask 077
  printf '%s' "$KEY_JSON" > /data/key.json
  chmod 600 /data/key.json
fi
: "${PEERS:?PEERS required}"
exec mapkd node \
  --genesis /data/genesis.json \
  --key /data/key.json \
  --listen "0.0.0.0:${LISTEN_PORT:-26656}" \
  --peers "$PEERS" \
  --data /data/node \
  --api "${API_ADDR:-127.0.0.1:27656}" \
  --prune-keep-blocks "${PRUNE_KEEP_BLOCKS:-5000}"
