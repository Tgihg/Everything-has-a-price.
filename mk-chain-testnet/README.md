# MAPK Mainnet Public Chain — 测试网脚手架

独立 L1 公链（Solana 式 PoS）的最小可编译脚手架。**当前是单机模拟链核心，
不是完整公链**：无 P2P 网络、无 BFT 共识、无状态同步。结构对齐 Cosmos SDK
（`x/mk` 发行模块），真链阶段把逻辑迁入 Cosmos SDK + CometBFT。

## 定版参数（2026-12-26）
- 2 秒出块；原生币 MK（1 MK = 1,000,000 umk）
- 每块奖励 5 MK，每 10,000,000 块 ×0.98，无总量上限
- 验证者质押门槛 12,000 MK，上限 105
- 预挖 1000 万 MK：团队 500 万 / 空投 250 万 / 流动性 250 万
- 手续费最低 0.01 MK，90% 给验证者、10% 销毁
- 抗量子：Ed25519 + ML-DSA(Dilithium) 混合签名（ML-DSA 接口预留，未实现）

## 目录
- `cmd/mapkd/` 节点入口（init 生成创世 / run 出块）
- `x/mk/types/` 定版参数；`x/mk/keeper/` 发行、手续费分账、验证者注册
- `chain/` 模拟链核心（账户、预挖、转账、出块）
- `crypto/` 混合签名接口（Ed25519 已实现，ML-DSA TODO）
- `scripts/` 初始化与启动脚本；`config/genesis.json` 创世配置

## 运行（需 Go 1.23+）
```bash
./scripts/init-testnet.sh        # 生成创世配置
./scripts/start-node.sh 5        # 2 秒/块出 5 个块
./scripts/start-node.sh 10 fast  # 快速演示
go test ./...                    # 单元测试
```

## 还差什么（真公链）
1. 真共识与网络层：Cosmos SDK + CometBFT（或自研 PoH+Tower BFT），多节点 P2P
2. 抗量子签名实现：接入 ML-DSA（circl/liboqs），账户与共识双签
3. EVM 兼容层、钱包、区块浏览器、RPC 服务
4. 服务器部署：测试网至少 4 台节点（验证者×2、种子、RPC/浏览器）
5. 安全审计（主网前）、验证者招募、合规咨询
