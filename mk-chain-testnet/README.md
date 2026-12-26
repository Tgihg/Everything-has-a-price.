# MAPK Mainnet Public Chain — 多节点测试网

独立 L1 公链（Solana 式 PoS）的**多节点测试网实现**：节点以独立进程通过 TCP
联网，验证者轮流提议区块、投票确认，支持 Ed25519 + ML-DSA-44 混合双签转账、质押进出与验证者动态加入、节点重启同步。

> ⚠️ 这是测试网，未经安全审计，**不能直接上主网**。与主网的差距见文末。

## 定版参数（2026-12-26，不要擅自修改）
- 2 秒出块；原生币 MK（1 MK = 1,000,000 umk）
- 每块奖励 5 MK，每 10,000,000 块 ×0.98，无总量上限
- 验证者质押门槛 12,000 MK，上限 105（质押/退出交易已实现，验证者集动态变更）
- 预挖 1000 万 MK：团队 500 万 / 空投 250 万 / 流动性 250 万
- 手续费最低 0.01 MK，90% 给出块验证者、10% 销毁
- 抗量子：Ed25519 + ML-DSA-44（NIST FIPS 204）混合双签，交易/提议/投票缺一拒绝

## 架构
```
cmd/mapkd/        CLI：init-testnet / keygen / node / send / stake / unstake / status / balance / run(旧模拟)
node/             多节点核心
  types.go        密钥与地址、创世、交易/区块/投票结构与签名校验
  state.go        状态（余额/nonce/发行/销毁）、区块应用、blocks.jsonl 持久化与重放
  node.go         TCP P2P（hello/提议/投票/确认/交易 gossip、区块同步）、
                  共识循环（轮流提议 + 超时换轮）、mempool、HTTP API
x/mk/types/       定版经济参数
x/mk/keeper/      发行曲线、手续费分账、验证者注册规则
chain/            旧单机模拟核心（保留兼容，mapkd run）
crypto/           混合双签（Ed25519 + ML-DSA-44，circl 实现）
scripts/          init-testnet.sh / run-4nodes.sh / start-node.sh(旧模拟)
web/              mk-wallet.html 钱包 / mk-explorer.html 区块浏览器（单文件网页）
docs/             实测记录
```

共识（简化 BFT）：
- 每高度由一名验证者提议（按地址排序轮转）；提议者掉线超过 2 个出块间隔，
  自动进入下一轮换人提议。
- 验证者校验区块（提议者、奖励、交易签名/余额/nonce、状态转换）后投票；
  收到 **2/3 以上**（votes×3 > 总数×2）投票才确认区块并落盘。
  4 验证者时需 3 票：单节点掉线链继续，2 节点掉线链暂停（安全优先）。
- 节点连接时互报高度，落后方自动向对端同步缺失区块；重启后从本地
  `blocks.jsonl` 重放恢复状态，再从 peers 追平。
- 状态在各节点由同一创世 + 同一已确认区块序列确定性得出。
- 验证者集按高度确定：质押/退出在区块 h 确认后，排期于 h+10 块生效
  （`valset_delay_blocks`，创世可配），提议轮转与投票 quorum 始终基于该高度
  生效集，避免集变更时各节点不一致。集变空时保留上一集防停摆。

技术取舍：当前用 Go 标准库 + Cloudflare circl（ML-DSA-44）实现，未用 Cosmos SDK——其依赖树
过重、当前环境拉取与编译成本高。经济参数与 keeper 逻辑保持独立，后续迁
Cosmos SDK + CometBFT 时可搬入；但共识/P2P 层届时会被 CometBFT 替换。

## 本地 4 节点运行（需 Go 1.23+）
```bash
./scripts/run-4nodes.sh            # 一键起 4 个验证者进程，2 秒/块，Ctrl+C 停止
# 另开终端：
./bin/mapkd status  --node http://127.0.0.1:27656
./bin/mapkd keygen  --name alice --out testnet-data/keys/alice.json
./bin/mapkd send    --key testnet-data/keys/team.json --to <alice地址> \
                    --amount-mk 3 --fee-mk 0.01 --node http://127.0.0.1:27657
./bin/mapkd balance --address <alice地址> --node http://127.0.0.1:27659
```
端口：P2P 26656–26659，HTTP API 27656–27659。数据与日志在 `testnet-data/`
（已 gitignore）。再次运行复用已有创世与数据，高度不回退；想重开一条新链
删掉 `testnet-data/` 即可。

单节点手动启动：
```bash
./bin/mapkd init-testnet --out testnet-data --validators 4
./bin/mapkd node --genesis testnet-data/genesis.json \
  --key testnet-data/keys/val1.json --listen 0.0.0.0:26656 \
  --peers 127.0.0.1:26657,127.0.0.1:26658,127.0.0.1:26659 \
  --data testnet-data/val1 --api 127.0.0.1:27656
```

HTTP API（无鉴权，仅测试网；全部带 CORS 头供网页跨域调用）：
- `GET /status` 链状态（高度/最新哈希/验证者数/累计发行/已销毁）
- `GET /blocks?limit=20` 最新区块列表（上限 100）
- `GET /block?height=N` 区块详情（含交易 tx_id 与投票）
- `GET /validators` 活跃验证者集 + 候选 + 解绑中列表（质押/余额/状态/
  解绑结束高度/待生效集变更/确认所需票数）
- `GET /account?address=` 余额 + nonce + 质押额与验证者状态
- `GET /tx?id=` 交易状态（mempool / 已确认及所在高度）
- `POST /tx` 提交已签名交易 JSON

## 质押与验证者动态加入
规则：
- **质押（stake）**：任意账户可质押 MK（可追加），币从可用余额锁定。
  累计 ≥ 12,000 MK 进入候选集；活跃集上限 105，按质押额降序取前 105，
  其余候选等待（追加质押可提升排名）。
- **生效延迟**：质押/退出在区块 h 上链后，验证者集变更于 h+10 块生效
  （创世参数 `valset_delay_blocks`）。生效后新验证者开始轮流提议与投票，
  quorum 按新集人数计算（如 4 人需 3 票、5 人需 4 票）。
- **退出（unstake）**：全部质押进入解绑期，默认 7 天 = 302,400 块
  （创世参数 `unbonding_blocks`；测试网初始化可用
  `init-testnet --unbonding-blocks <块数>` 缩短）。集变更延迟生效后不再
  提议/投票；解绑期内不能重新质押；期满质押币自动回到可用余额。
- **收益**：无额外质押利息。验证者收益 = 出块奖励 5 MK/块（轮流提议）
  + 交易手续费 90% 分成（10% 销毁）。
- **罚没（slashing）本期未实现**：双签/长期离线暂无惩罚，主网前必须补。

成为验证者的完整步骤：
```bash
# 1) 生成密钥，启动普通节点先同步（peers 填现有节点 P2P 地址）
./bin/mapkd keygen --name val5 --out keys/val5.json
./bin/mapkd node --genesis genesis.json --key keys/val5.json   --listen 0.0.0.0:26656 --peers <现有节点IP>:26656,...   --data data/val5 --api 127.0.0.1:27656
# 2) 给该地址转入 >= 12000 MK（加手续费），然后质押
./bin/mapkd stake --key keys/val5.json --amount-mk 12000 --name val5   --node http://127.0.0.1:27656
# 3) 等集变更延迟生效后自动开始提议/投票；用 /validators 确认状态 active
./bin/mapkd status --node http://127.0.0.1:27656
# 退出：
./bin/mapkd unstake --key keys/val5.json --node http://127.0.0.1:27656
```
也可以在钱包网页（web/mk-wallet.html「质押成为验证者」）里质押/退出，
手续费自动填最低 0.01 MK。注意：质押后必须保持节点在线出块/投票，
节点不在线会拖慢出块（轮次超时换人）且拿不到奖励。

## 抗量子混合签名（Ed25519 + ML-DSA-44）
- **为什么双签**：量子威胁主要在签名——Shor 算法可破解 Ed25519 这类椭圆曲线
  签名。ML-DSA 是 NIST FIPS 204 标准化的后量子签名。双签要求两个签名都验过
  才接受：Ed25519 将来被量子攻破时攻击者仍需伪造 ML-DSA；ML-DSA 若被发现
  缺陷，Ed25519 仍保底。这是基于 NIST 标准的混合方案，不宣称「绝对抗量子」。
- **参数集**：ML-DSA-44（公钥 1312B、签名 2420B、种子 32B），三档中体积最小。
  Go 侧用 Cloudflare circl v1.6.1，钱包 JS 用 noble-post-quantum v0.8.1（MIT）。
- **全链双签**：转账/质押/退出交易、区块提议、验证者投票都必须双签齐全，
  缺一个或任一验不过即拒绝。签名消息带 v2 域分隔（如
  `mapk-testnet-1|v2|tx|from|to|amount_umk|fee_umk|nonce`），旧单签不兼容。
- **地址**：`mapk1 + hex(sha256(edPub||mlPub)[:20])`，绑定两把公钥，格式不变。
- **密钥备份**：混合私钥 = Ed25519 种子(32B) + ML-DSA 种子(32B)，钱包导出为
  128 位 hex 一串；节点密钥文件 v2 含 `mldsa_seed_hex`/`mldsa_pubkey_hex`。
  ⚠️ 两部分缺一不可，丢了无法恢复；旧版纯 Ed25519 私钥/密钥文件已明确拒绝
  导入（不静默降级），需生成新钱包、地址会变，旧地址资产先转出。
- **代价（实测）**：交易 JSON 约 7.9KB（旧单签约 350B，约 22 倍）；空块落盘
  约 29KB（旧约 1.2KB）。Go 双签/验签各约 99µs（纯 Ed25519 验签 52µs），
  4 节点仍稳定 2 秒/块——瓶颈不在算力，在体积/带宽，吞吐低于纯 Ed25519 链。

## 钱包与区块浏览器（web/）
单文件网页，无外部 CDN 依赖，手机浏览器可用：
- `web/mk-explorer.html`：链状态、验证者、最新区块（2 秒自动刷新，点开看
  详情和交易）、按地址查余额 / 按高度查区块。
- `web/mk-wallet.html`：生成新钱包、导入私钥、查余额/质押状态、本地双签转账、质押/退出验证者、
  导出私钥。Ed25519 纯 JS 实现（RFC 8032）+ ML-DSA-44 内嵌
  @noble/post-quantum v0.8.1（MIT，打包约 27KB），JS 与 Go 签名已互验，
  **私钥只在本机浏览器生成/签名/可选保存，绝不上传**。

用法：先按上面起 4 节点，再用浏览器打开两个页面（或部署到任意静态托管，
如 mapk.love/mk-wallet.html、mapk.love/mk-explorer.html）。页面默认连
`http://127.0.0.1:27656`；远程打开时把页面顶部的「节点 API 地址」改成
你节点的公网 API 地址（保存在浏览器 localStorage）。

> ⚠️ 安全警告：测试网专用，测试币无价值，**不要往测试网地址转主网资产**；
> 私钥导出后离线保存，不要发给任何人。节点 API 无鉴权，不要直接把 API
> 端口暴露公网；确需公网访问请走 HTTPS 反向代理并自行限流。

测试：
```bash
go build ./... && go vet ./... && go test ./...
```
含 4 节点集成测试（出块、转账到账、杀节点重启同步）与动态验证者集成测试
（第 5 节点质押加入提议、创世验证者退出解绑返还、链不停摆）。

## 部署到 4 台 VPS
1. 每台装 Go 1.23+，拉取本仓库 `mk-chain-testnet/`，`go build -o bin/mapkd ./cmd/mapkd`。
2. 在一台机器上 `init-testnet --validators 4` 生成创世与密钥；把 `genesis.json`
   分发到 4 台，**每台只放自己的 `valN.json` 密钥**（权限 600，勿外传）。
3. 防火墙：每台放行 P2P 端口 `26656/tcp`（仅对其他 3 台 IP 放行更佳）；
   API 端口 `27656` 默认只绑 127.0.0.1，不要对公网开放（无鉴权）。
4. 每台启动（把 peers 换成其他 3 台的公网 IP）：
```bash
./bin/mapkd node --genesis genesis.json --key val1.json \
  --listen 0.0.0.0:26656 \
  --peers <IP2>:26656,<IP3>:26656,<IP4>:26656 \
  --data data/val1 --api 127.0.0.1:27656
```
5. 用 systemd 或 tmux/nohup 常驻；监控 `GET /status` 的 height 是否持续增长、
   4 台 last_hash 是否一致。单台掉线可直接重启同命令，会自动同步追平。
6. 配置建议：2 核 2G 起步可跑测试网；正式验证者建议 4 核 4G+、SSD、独立机房分散部署。

## 实测记录
2026-12-26 本机 4 进程实测（2 秒/块）：连续出块至高度 6（约 13 秒）、
team→alice 签名转账 3 MK 在 4 节点余额一致、杀 val4 后其余 3 节点高度
9→13 继续增长、重启 val4 后同步至高度 16 且 last_hash 与 val1 一致。
完整输出见 `docs/verification-2026-12-26.log`。

2026-12-26 钱包/浏览器实测：用钱包页面内嵌的同一份 JS 签名代码导入 team
密钥（地址与密钥文件一致）、生成新钱包 alice，team→alice 转 2.5 MK 在
高度 7 上链、val4 节点查到余额 2.5 MK；alice→team 转回 0.5 MK 在高度 8
上链，alice 余额 1.99 MK（含 0.01 手续费），累计销毁 0.002 MK。
完整输出见 `docs/verification-wallet-2026-12-26.log`。

2026-12-27 质押进出实测（解绑期缩短为 30 块、集延迟 10 块、出块加速
500ms）：4 创世节点 + val5 普通节点，team 转 20,000 MK 给 val5，val5 用
钱包页面同一份 JS 代码签名质押 12,000 MK 在高度 11 上链，延迟生效后验证者
集变 5 人（quorum 4/5），val5 在高度 25 提议出块（4 票确认）；创世验证者
val1 申请退出，集延迟生效后变 4 人（quorum 3/4）、val1 解绑中，链继续出块，
解绑期满（高度 57）12,000 MK 返还，val1 余额 12,044.99 MK。
完整输出见 `docs/verification-staking-2026-12-27.log`。

2026-12-27 ML-DSA 混合双签实测：4 节点混合签名链 20 秒出 10 块（稳定
2 秒/块）；钱包页面内嵌 JS 生成混合钱包（16ms），team 转 20,000 MK 到账，
JS 双签转账 2.5 MK（高度 12）与质押 12,000 MK（高度 13）上链，延迟生效后
成为第 5 名活跃验证者（quorum 4/5）；缺 ML-DSA 签名、缺 Ed25519 签名、
篡改任一签名的交易均被节点 HTTP 400 拒绝；JS↔Go 签名互验通过。
完整输出见 `docs/verification-mldsa-2026-12-27.log`。

## 与主网的差距（诚实清单）
1. **未经安全审计**；共识为简化 BFT（单轮投票、无完整 view-change/锁定规则
   证明），拜占庭容错未经形式化验证与对抗测试。
2. ML-DSA-44 混合双签已实现，但未经审计；签名体积大（交易约 7.9KB），
   高吞吐场景需再优化（如公钥只在首次上链、聚合签名等，未做）。
3. **无 EVM 兼容层**、无智能合约；钱包/区块浏览器已有测试网网页版
   （web/），但无钱包 App、无公开 RPC 网关，API 无鉴权/无限流。
4. 质押/退出与验证者动态进出已实现，但**无罚没（slashing）**：双签、
   长期离线无惩罚；无委托质押（delegation），质押只能自质押。
5. P2P 无加密与节点身份认证（明文 TCP），无 peer 发现（靠静态 peers 列表），
   无抗 DoS 限流；API 无鉴权。
6. 无状态修剪/快照同步，长链全量重放启动；无链上治理与升级机制。
7. 主网前还需：公开测试网长期运行、验证者招募与创世仪式、审计、合规咨询、
   密钥管理（HSM/离线签名）与监控告警体系。
