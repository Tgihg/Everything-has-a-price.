# Altare + Railway 两节点部署包

目标分工（2026-12-29 审查结论）：

| 平台 | 角色 | 免费额度要点 | 修剪窗口 |
|---|---|---|---|
| Altare Always Free | 1 个长期验证者节点 | 4GB 内存 / 1.25 共享核 / 15GB 盘 / 1 槽位 / 1 端口，不睡眠、不绑卡，需绑手机号 | `--prune-keep-blocks 100000`（默认） |
| Railway Free | 临时/备用节点（建议先作非验证者中继，验证稳定后再考虑验证者） | 每月 $5 额度、单服务 ≤0.5GB 内存、仅 1 个 0.5GB 卷，P2P 持续出站保持唤醒并烧额度 | `--prune-keep-blocks 5000` |

磁盘实测（空交易、2 秒/块、43200 块/天）：

| 格式 | 4 验证者 | 5 验证者 |
|---|---|---|
| 旧格式 | 37,221 B/块，1.61 GB/天 | 45,182 B/块，1.95 GB/天 |
| v2 紧凑（完整签名） | 17,547 B/块，0.76 GB/天 | 21,001 B/块，0.91 GB/天 |
| 修剪后（剥离投票/提议签名） | 561 B/块，24.2 MB/天 | 609 B/块，26.3 MB/天 |

按默认窗口估算（5 验证者、空交易）：Altare 最近 10 万块完整数据约 2.1GB，
之后每天新增约 26MB，15GB 盘约可跑 16 个月；Railway 保留 5000 块完整数据
约 105MB，0.5GB 卷约可跑两周，之后须迁移/扩容/清数据从归档节点重同步。
有交易时增长更快（每笔交易约 7.9KB 且修剪后仍保留交易本体）。

## 铁律（先读）

1. **同一验证者密钥只能在一个节点运行。** 迁移时先停旧节点、确认进程
   退出，再在新平台启动；双开会在同高度同轮次签两个不同区块，
   触发双签罚没（5% 质押 + 永久除名）。
2. **至少保留一个归档节点**（`--prune-keep-blocks 0`，如现有主节点/
   Codespaces 节点）。修剪节点拒绝为新节点提供修剪区同步（会回
   `sync_error` 明确报错），新节点只能从归档节点完整同步；
   目前没有快照同步，链越长全量同步越慢。
3. **密钥只由 Liu 本人生成/上传**，不进仓库、不进聊天、不发给任何人。
   平台上文件权限 600；Railway 用 Secret 变量注入（平台可见，
   这是免费托管的固有风险，所以 Railway 优先放非验证者或临时验证者）。
4. 两平台条款都禁加密货币**挖矿**。MK 节点是 PoS/BFT 投票、低 CPU，
   不是挖矿；但自动检测可能误判。被封时走申诉/迁移（见文末），
   **不要开小号绕过**（Altare 一人一号，Railway 多账号刷额度同样违规）。
5. API 无鉴权（仅限流）。默认只绑 `127.0.0.1`；要公开 RPC 再单独开
   端口/域名，并接受任何人可提交已签名交易的事实。

## 谁做什么

- **Liu 本人**：注册两平台、绑手机号/GitHub 验证、上传密钥、确认端口
  与额度、在手机上看日志/状态截图回报。
- **Muse**：备二进制/部署文件、写启动参数、根据截图排查、监控高度与
  `earliest_full_height`、修剪窗口调整建议。

## 一、Altare 长期验证者节点

### 1. 注册与创建 Sandbox（Liu，手机）

1. 打开 `console.altare.gg`，邮箱注册（不绑卡）。
2. 按提示下载官方 App 并**绑定手机号**解锁免费托管；Discord 可选
   （领 bolts/加端口时才需要）。
3. 新建应用：Apps → New app → Software → Sandboxes，选 Debian/Ubuntu，
   区域优先新加坡（离国内近）或洛杉矶；资源拉满：4GB 内存、125% CPU、
   15GB 磁盘（免费只有 1 个槽位，开了 Sandbox 就不能再开别的）。
4. Settings → General：**关闭 Pause when idle**（否则闲置自动停机，
   验证者离线超窗口会被监禁 1 天）。
5. Network：确认分配的公网端口（主端口给 SSH，P2P 需要一个端口分配；
   免费含 1 个，额外端口 11.25 bolts）。记下公网地址形如
   `<节点>.altare.global:<端口>`，这是其他节点 peers 里要填的地址。

### 2. 上传与启动

在 Sandbox 网页终端或 SSH 里：

```bash
mkdir -p ~/mk-node && cd ~/mk-node
# 上传三样东西（SFTP/控制台文件管理，密钥由 Liu 本人传）：
#   mapkd        linux/amd64 静态二进制（Muse 备好，校验 sha256 后再传）
#   genesis.json 主网创世（公开文件）
#   key.json     本节点验证者密钥，权限 600
chmod +x mapkd && chmod 600 key.json
apt-get update && apt-get install -y tmux curl   # 镜像精简时需要
```

把仓库 `deploy/altare/run-node.sh` 传到 `~/mk-node/`，改其中
`PEERS` 为现有节点公网地址（逗号分隔），`P2P_PORT` 用控制台分配端口
（脚本默认读 `$SERVER_PORT`）。然后：

```bash
tmux new -s mk './run-node.sh'   # Ctrl+B D 脱离；tmux attach -t mk 回看
curl -s http://127.0.0.1:27656/status   # 看 height 增长、earliest_full_height
tail -f logs/node.log
```

等价手动命令（不用守护脚本时）：

```bash
./mapkd node --genesis genesis.json --key key.json \
  --listen 0.0.0.0:<分配端口> --peers <peer1>,<peer2> \
  --data data --api 127.0.0.1:27656 --prune-keep-blocks 100000
```

注意：Sandbox 无 systemd，平台重启/迁移后进程不会自启，要重新进
tmux 拉起（数据文件保留）。新节点首次同步必须连归档节点：
peers 里至少包含一个归档节点地址。

### 3. 若这是迁移现有验证者

先在旧机器停节点并确认退出（看日志/进程），再在 Altare 启动；
启动后核对 `/status` 的 `address` 与原验证者一致、height 追平、
`last_hash` 与其他节点一致。旧机器数据保留至少一周再删。

## 二、Railway 临时/备用节点

### 1. 注册与验证（Liu，手机）

1. 打开 `railway.com`，用 GitHub 登录并完成验证（未验证的 Limited
   Trial 出站网络受限、端口受限，P2P 可能连不通）。
2. 新建 Project → Deploy from GitHub repo（本仓库），
   Settings 里把 Dockerfile 路径设为 `deploy/railway/Dockerfile`，
   Root Directory 为仓库根。
3. 给服务挂 Volume，Mount Path 填 `/data`（Free 档 0.5GB）。
4. Settings → Networking → TCP Proxy：内部端口填 `26656`，
   记下生成的 `*.proxy.rlwy.net:<端口>`，这是 peers 地址。
   HTTP 域名先**不要**生成（API 默认不公开）。

### 2. 变量（Variables，Liu 本人填）

| 变量 | 值 |
|---|---|
| `PEERS` | 现有节点公网地址，逗号分隔（至少含一个归档节点） |
| `KEY_JSON` | 本节点密钥文件内容（Secret；非验证者可新生成一把普通节点密钥） |
| `GENESIS_JSON_B64` | `genesis.json` 的 base64（Muse 可备好这串公开数据） |
| `PRUNE_KEEP_BLOCKS` | `5000`（默认即是，可不填） |

部署后看 Deploy Logs：出现「确认区块 height=…」持续增长即同步成功。
入口脚本见 `deploy/railway/entrypoint.sh`，密钥首次启动写入
`/data/key.json`（600），之后重启复用卷内文件。

### 3. 额度与寿命提醒

- P2P 节点持续有出站流量，Free 服务不会睡眠，$5 额度按 CPU/内存/
  出站流量持续扣；**额度烧完服务停到下个周期**。每周看一次
  Railway Usage 页，预估撑不到月底就提前迁移，别等验证者被监禁。
- 0.5GB 卷 + 保留 5000 块约两周填满（见开头估算）。到期处理三选一：
  升级 Hobby（$5/月、卷 5GB、常开）；迁移到 Altare/其他机器；
  或停服删卷、重新从归档节点同步（链长时同步慢且烧出站额度）。
- 试用期（新账号 30 天）不睡眠、1GB 内存，但卷仍 0.5GB，
  且试用卷在额度过期 30 天后会被删——别把唯一数据放这里。

## 三、备份与监控

- **数据快照**：Altare 每周用控制台 Snapshot（免费 3 个）或
  `tar czf backup.tgz data/` 后下载到手机/网盘；Railway 卷无快照，
  靠归档节点重同步，不单独备份。
- **密钥备份**：Liu 线下保存（纸/密码管理器），与平台数据分开。
- **日常看三样**：`/status` 的 `height` 是否增长、`last_hash` 是否与
  其他节点一致、`earliest_full_height` 与磁盘剩余（`df -h`）。
  高度停滞 + `round` 持续攀升 = quorum 不足，先查其他验证者在线数。
- **离线监禁**：验证者在最近 1000 块错过 >50% 投票会被监禁 1 天
  （43200 块），期满用 `mapkd unjail --key key.json --node http://127.0.0.1:27656`
  申请回归。平台维护/额度停服前先预估离线时长。

## 四、被封号/误判挖矿时迁移

1. 先确认旧实例是否还在运行（控制台/日志）。**只要不确定它停没停，
   就不要在别处用同一验证者密钥启动**——宁可离线被监禁，也不要双签除名。
2. 能导出就导出 `data/`（blocks.jsonl + state.json）；不能导出就放弃，
   新机器从归档节点重同步。
3. 向平台申诉（模板，英文）：
   > Our workload is a proof-of-stake BFT validator node for a small
   > blockchain testnet/mainnet. It does not mine cryptocurrency and
   > uses minimal CPU (block voting every 2 seconds). Please review
   > the restriction; we are happy to provide the open-source code.
4. 申诉期间把节点迁到另一平台或便宜 VPS；不要注册小号绕过封禁。
5. 迁移完成后更新所有节点的 peers 列表（新公网地址），逐个重启生效。

## 五、上线检查清单

- [ ] 归档节点在线且 peers 含它（新节点首同步）
- [ ] Altare：Pause when idle 已关、端口已分配、tmux 守护在跑
- [ ] Railway：GitHub 已验证、Volume 挂 `/data`、TCP Proxy 已建、变量齐全
- [ ] 两节点 `/status` height 增长、last_hash 与全网一致
- [ ] 同一验证者密钥确认只在一处运行
- [ ] 密钥线下备份完成；数据快照做了一份
- [ ] 日历提醒：Railway 额度/卷容量每周检查，约两周内处理扩容或迁移
