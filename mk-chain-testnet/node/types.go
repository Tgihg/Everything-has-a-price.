// Package node 实现多节点测试网：TCP P2P、轮流提议 + 2/3 投票确认（简化 BFT）、
// Ed25519 + ML-DSA-44 混合双签（交易/提议/投票缺一拒绝）、mempool、区块同步与持久化。
// 这是测试网实现，未经审计，不可直接上主网。
package node

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	mapkcrypto "github.com/mapk/mapk-chain/crypto"
	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

// ---------- 密钥与地址 ----------

// AddressFromPubKeys 由混合公钥派生地址：mapk1 + hex(sha256(edPub||mlPub)[:20])
func AddressFromPubKeys(edPub, mlPub []byte) string {
	return mapkcrypto.Address(edPub, mlPub)
}

// KeyFile 混合密钥文件 v2：Ed25519 + ML-DSA-44 双密钥。
// privkey_hex 为 Ed25519 私钥（64B，含公钥）；mldsa_seed_hex 为 ML-DSA 种子（32B，
// 公钥/私钥均由种子确定性派生）。备份时两部分缺一不可。
type KeyFile struct {
	Version      int    `json:"version"`
	Name         string `json:"name"`
	Address      string `json:"address"`
	PubKeyHex    string `json:"pubkey_hex"`       // Ed25519 公钥 32B
	PrivKeyHex   string `json:"privkey_hex"`      // Ed25519 私钥 64B（测试网密钥，勿用于主网资产）
	MLDSAPubHex  string `json:"mldsa_pubkey_hex"` // ML-DSA-44 公钥 1312B
	MLDSASeedHex string `json:"mldsa_seed_hex"`   // ML-DSA-44 种子 32B
	hybrid       *mapkcrypto.HybridKey
}

func GenerateKey(name string) (*KeyFile, error) {
	hk, err := mapkcrypto.GenerateHybridKey()
	if err != nil {
		return nil, err
	}
	return &KeyFile{
		Version:      2,
		Name:         name,
		Address:      hk.Address(),
		PubKeyHex:    hex.EncodeToString(hk.EdPub),
		PrivKeyHex:   hex.EncodeToString(hk.EdPriv),
		MLDSAPubHex:  hex.EncodeToString(hk.MLPub),
		MLDSASeedHex: hex.EncodeToString(hk.MLSeed[:]),
		hybrid:       hk,
	}, nil
}

func (k *KeyFile) Save(path string) error {
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func LoadKey(path string) (*KeyFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var k KeyFile
	if err := json.Unmarshal(b, &k); err != nil {
		return nil, err
	}
	if k.MLDSASeedHex == "" || k.MLDSAPubHex == "" {
		return nil, errors.New("旧版密钥文件只有 Ed25519、无 ML-DSA 混合密钥，已不兼容：请用 keygen 重新生成混合密钥（地址会变，旧地址资产需先转出）")
	}
	hk, err := k.HybridKey()
	if err != nil {
		return nil, err
	}
	if hk.Address() != k.Address {
		return nil, errors.New("key file address does not match hybrid pubkeys")
	}
	return &k, nil
}

// HybridKey 解析并缓存混合密钥
func (k *KeyFile) HybridKey() (*mapkcrypto.HybridKey, error) {
	if k.hybrid != nil {
		return k.hybrid, nil
	}
	priv, err := k.PrivKey()
	if err != nil {
		return nil, err
	}
	mlSeed, err := hex.DecodeString(k.MLDSASeedHex)
	if err != nil || len(mlSeed) != mapkcrypto.MLDSASeedSize {
		return nil, errors.New("invalid mldsa seed in key file (need 32 bytes)")
	}
	hk, err := mapkcrypto.HybridKeyFromSeeds(priv.Seed(), mlSeed, nil)
	if err != nil {
		return nil, err
	}
	if hex.EncodeToString(hk.MLPub) != k.MLDSAPubHex {
		return nil, errors.New("mldsa pubkey does not match seed in key file")
	}
	k.hybrid = hk
	return hk, nil
}

// SignHybrid 对消息双签，返回两个签名的 hex
func (k *KeyFile) SignHybrid(msg []byte) (edSigHex, mlSigHex string, err error) {
	hk, err := k.HybridKey()
	if err != nil {
		return "", "", err
	}
	edSig, mlSig, err := hk.Sign(msg)
	if err != nil {
		return "", "", err
	}
	return hex.EncodeToString(edSig), hex.EncodeToString(mlSig), nil
}

func (k *KeyFile) PubKey() (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(k.PubKeyHex)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("invalid pubkey in key file")
	}
	return ed25519.PublicKey(b), nil
}

func (k *KeyFile) PrivKey() (ed25519.PrivateKey, error) {
	b, err := hex.DecodeString(k.PrivKeyHex)
	if err != nil || len(b) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid privkey in key file")
	}
	return ed25519.PrivateKey(b), nil
}

// ---------- 创世 ----------

type GenesisValidator struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	PubKeyHex   string `json:"pubkey_hex"`       // Ed25519 公钥
	MLDSAPubHex string `json:"mldsa_pubkey_hex"` // ML-DSA-44 公钥
	StakeUMK    int64  `json:"stake_umk"`        // 自质押
	// TotalWeightUMK 总权重 = 自质押 + 委托总额（活跃集排序依据；创世为自质押）
	TotalWeightUMK int64 `json:"total_weight_umk,omitempty"`
}

type Genesis struct {
	ChainID     string             `json:"chain_id"`
	ChainName   string             `json:"chain_name"`
	Validators  []GenesisValidator `json:"validators"`
	Allocations map[string]int64   `json:"allocations_umk"` // 预挖分配，总额须 = 1000 万 MK
	// UnbondingBlocks 退出解绑期（块数），0 = 默认 7 天（302400 块，2 秒/块）
	UnbondingBlocks int64 `json:"unbonding_blocks,omitempty"`
	// ValSetDelayBlocks 验证者集变更延迟生效块数，0 = 默认 10 块
	ValSetDelayBlocks int64 `json:"valset_delay_blocks,omitempty"`
	// ---- 罚没参数（2026-12-27 新增，0 = 默认值）----
	// SlashDoubleSignBps 双签罚没比例（基点），默认 500 = 质押的 5%
	SlashDoubleSignBps int64 `json:"slash_double_sign_bps,omitempty"`
	// SlashReporterRewardBps 举报奖励占罚没额比例（基点），默认 1000 = 10%，其余销毁
	SlashReporterRewardBps int64 `json:"slash_reporter_reward_bps,omitempty"`
	// DowntimeWindowBlocks 离线统计滑动窗口（块数），默认 1000
	DowntimeWindowBlocks int64 `json:"downtime_window_blocks,omitempty"`
	// DowntimeMissThresholdBps 窗口内错过投票比例阈值（基点），默认 5000 = >50% 监禁
	DowntimeMissThresholdBps int64 `json:"downtime_miss_threshold_bps,omitempty"`
	// JailBlocks 离线监禁时长（块数），默认 43200 = 1 天（2 秒/块）
	JailBlocks int64 `json:"jail_blocks,omitempty"`
	// ---- 委托质押参数（2026-12-27 新增，0 = 默认值）----
	// MinDelegationUMK 最低委托额（umk），默认 1 MK
	MinDelegationUMK int64 `json:"min_delegation_umk,omitempty"`
	// DefaultCommissionBps 验证者默认佣金（基点），默认 1000 = 10%
	DefaultCommissionBps int64 `json:"default_commission_bps,omitempty"`
	// MaxCommissionBps 佣金上限（基点），默认 5000 = 50%
	MaxCommissionBps int64 `json:"max_commission_bps,omitempty"`
	// CommissionDelayBlocks 佣金变更延迟生效块数，默认 100（防钓鱼式突然涨佣金）
	CommissionDelayBlocks int64 `json:"commission_delay_blocks,omitempty"`
	// RedelegateCooldownBlocks 转委托冷却期（块数），默认 302400 = 7 天：
	// 经转委托进入某验证者的委托，在冷却期内不得再从该验证者转出（防刷/防逃罚）
	RedelegateCooldownBlocks int64 `json:"redelegate_cooldown_blocks,omitempty"`
	// ---- 自动复投参数（2026-12-27 新增，0 = 默认值）----
	// AutoCompoundMinUMK 复投触发阈值：可领取收益达到该额才自动转委托，默认 1 MK
	AutoCompoundMinUMK int64 `json:"auto_compound_min_umk,omitempty"`
	// AutoCompoundIntervalBlocks 复投结算间隔（块数），默认 10（约 20 秒结算一次）
	AutoCompoundIntervalBlocks int64 `json:"auto_compound_interval_blocks,omitempty"`
	// AutoCompoundMaxPerBlock 每块最多结算的复投笔数（防委托人过多拖慢出块），默认 1000
	AutoCompoundMaxPerBlock int64 `json:"auto_compound_max_per_block,omitempty"`
}

const (
	DefaultUnbondingBlocks   = 7 * 24 * 3600 / types.BlockTimeSeconds // 7 天
	DefaultValSetDelayBlocks = 10

	DefaultSlashDoubleSignBps       = 500   // 5%
	DefaultSlashReporterRewardBps   = 1000  // 罚没额的 10%
	DefaultDowntimeWindowBlocks     = 1000  // 滑动窗口 1000 块
	DefaultDowntimeMissThresholdBps = 5000  // 错过 >50%
	DefaultJailBlocks               = 43200 // 1 天

	DefaultMinDelegationUMK         = 1_000_000 // 最低委托 1 MK
	DefaultCommissionBps            = 1000      // 默认佣金 10%
	DefaultMaxCommissionBps         = 5000      // 佣金上限 50%
	DefaultCommissionDelayBlocks    = 100       // 佣金变更延迟 100 块生效
	DefaultRedelegateCooldownBlocks = 302400    // 转委托冷却 7 天（与解绑期一致）
	DefaultAutoCompoundMinUMK       = 1_000_000 // 复投阈值 1 MK
	DefaultAutoCompoundInterval     = 10        // 每 10 块结算一次
	DefaultAutoCompoundMaxPerBlock  = 1000      // 每块最多结算 1000 笔复投
)

func (g *Genesis) SlashDoubleSignRate() int64 {
	if g.SlashDoubleSignBps > 0 {
		return g.SlashDoubleSignBps
	}
	return DefaultSlashDoubleSignBps
}

func (g *Genesis) SlashReporterRewardRate() int64 {
	if g.SlashReporterRewardBps > 0 {
		return g.SlashReporterRewardBps
	}
	return DefaultSlashReporterRewardBps
}

func (g *Genesis) DowntimeWindow() int64 {
	if g.DowntimeWindowBlocks > 0 {
		return g.DowntimeWindowBlocks
	}
	return DefaultDowntimeWindowBlocks
}

func (g *Genesis) DowntimeMissThreshold() int64 {
	if g.DowntimeMissThresholdBps > 0 {
		return g.DowntimeMissThresholdBps
	}
	return DefaultDowntimeMissThresholdBps
}

func (g *Genesis) JailPeriod() int64 {
	if g.JailBlocks > 0 {
		return g.JailBlocks
	}
	return DefaultJailBlocks
}

func (g *Genesis) MinDelegation() int64 {
	if g.MinDelegationUMK > 0 {
		return g.MinDelegationUMK
	}
	return DefaultMinDelegationUMK
}

func (g *Genesis) DefaultCommission() int64 {
	if g.DefaultCommissionBps > 0 {
		return g.DefaultCommissionBps
	}
	return DefaultCommissionBps
}

func (g *Genesis) MaxCommission() int64 {
	if g.MaxCommissionBps > 0 {
		return g.MaxCommissionBps
	}
	return DefaultMaxCommissionBps
}

func (g *Genesis) CommissionDelay() int64 {
	if g.CommissionDelayBlocks > 0 {
		return g.CommissionDelayBlocks
	}
	return DefaultCommissionDelayBlocks
}

func (g *Genesis) RedelegateCooldown() int64 {
	if g.RedelegateCooldownBlocks > 0 {
		return g.RedelegateCooldownBlocks
	}
	return DefaultRedelegateCooldownBlocks
}

func (g *Genesis) AutoCompoundMin() int64 {
	if g.AutoCompoundMinUMK > 0 {
		return g.AutoCompoundMinUMK
	}
	return DefaultAutoCompoundMinUMK
}

func (g *Genesis) AutoCompoundInterval() int64 {
	if g.AutoCompoundIntervalBlocks > 0 {
		return g.AutoCompoundIntervalBlocks
	}
	return DefaultAutoCompoundInterval
}

func (g *Genesis) AutoCompoundMax() int64 {
	if g.AutoCompoundMaxPerBlock > 0 {
		return g.AutoCompoundMaxPerBlock
	}
	return DefaultAutoCompoundMaxPerBlock
}

func (g *Genesis) UnbondingPeriod() int64 {
	if g.UnbondingBlocks > 0 {
		return g.UnbondingBlocks
	}
	return DefaultUnbondingBlocks
}

func (g *Genesis) ValSetDelay() int64 {
	if g.ValSetDelayBlocks > 0 {
		return g.ValSetDelayBlocks
	}
	return DefaultValSetDelayBlocks
}

// validChainID 链ID格式：小写字母/数字/连字符，3..64 字符（签名域分隔用）
func validChainID(id string) bool {
	if len(id) < 3 || len(id) > 64 {
		return false
	}
	for i, c := range id {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (c == '-' && i > 0) {
			continue
		}
		return false
	}
	return true
}

// isPlaceholderAddr 主网创世模板占位符地址（REPLACE_... 等）不得直接启动
func isPlaceholderAddr(addr string) bool {
	return strings.Contains(addr, "REPLACE") || strings.Contains(addr, "PLACEHOLDER") || strings.Contains(addr, "TODO")
}

func (g *Genesis) Validate() error {
	if !validChainID(g.ChainID) {
		return fmt.Errorf("bad chain_id %q (want e.g. %s or %s)", g.ChainID, types.ChainID, types.MainnetChainID)
	}
	if g.ChainName == "" {
		return errors.New("chain_name required")
	}
	if g.UnbondingBlocks < 0 || g.ValSetDelayBlocks < 0 {
		return errors.New("unbonding_blocks / valset_delay_blocks must be >= 0")
	}
	if g.MinDelegationUMK < 0 || g.DefaultCommissionBps < 0 || g.DefaultCommissionBps > 10000 ||
		g.MaxCommissionBps < 0 || g.MaxCommissionBps > 10000 || g.CommissionDelayBlocks < 0 ||
		(g.MaxCommissionBps > 0 && g.DefaultCommissionBps > g.MaxCommissionBps) ||
		g.RedelegateCooldownBlocks < 0 ||
		g.AutoCompoundMinUMK < 0 || g.AutoCompoundIntervalBlocks < 0 || g.AutoCompoundMaxPerBlock < 0 {
		return errors.New("delegation params out of range (commission bps 0..10000, default <= max)")
	}
	if g.SlashDoubleSignBps < 0 || g.SlashDoubleSignBps > 10000 ||
		g.SlashReporterRewardBps < 0 || g.SlashReporterRewardBps > 10000 ||
		g.DowntimeMissThresholdBps < 0 || g.DowntimeMissThresholdBps >= 10000 ||
		g.DowntimeWindowBlocks < 0 || g.JailBlocks < 0 {
		return errors.New("slashing params out of range (bps 0..10000, miss threshold <10000, blocks >=0)")
	}
	if len(g.Validators) == 0 || len(g.Validators) > types.MaxValidators {
		return fmt.Errorf("validator count must be 1..%d", types.MaxValidators)
	}
	seen := map[string]bool{}
	for _, v := range g.Validators {
		if isPlaceholderAddr(v.Address) || isPlaceholderAddr(v.PubKeyHex) || isPlaceholderAddr(v.MLDSAPubHex) {
			return fmt.Errorf("validator %s still has placeholder address/pubkey: replace with real hybrid wallet before launch", v.Name)
		}
		if v.StakeUMK < types.ValidatorMinStakeUMK {
			return fmt.Errorf("validator %s stake below 12000 MK", v.Name)
		}
		pub, err := hex.DecodeString(v.PubKeyHex)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return fmt.Errorf("validator %s bad ed25519 pubkey", v.Name)
		}
		mlPub, err := hex.DecodeString(v.MLDSAPubHex)
		if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
			return fmt.Errorf("validator %s bad mldsa pubkey (need ML-DSA-44 hybrid key)", v.Name)
		}
		if AddressFromPubKeys(pub, mlPub) != v.Address {
			return fmt.Errorf("validator %s address/hybrid pubkeys mismatch", v.Name)
		}
		if seen[v.Address] {
			return fmt.Errorf("duplicate validator %s", v.Address)
		}
		seen[v.Address] = true
	}
	var total int64
	for addr, amt := range g.Allocations {
		if isPlaceholderAddr(addr) {
			return fmt.Errorf("premine allocation %s is a placeholder: replace with real hybrid wallet address before launch", addr)
		}
		if !strings.HasPrefix(addr, "mapk1") || len(addr) != 45 {
			return fmt.Errorf("bad allocation address %s (want mapk1 + 40 hex)", addr)
		}
		if amt < 0 {
			return fmt.Errorf("negative allocation for %s", addr)
		}
		total += amt
	}
	for _, v := range g.Validators {
		total += v.StakeUMK
	}
	var want int64 = types.PremineTeamUMK + types.PremineAirdropUMK + types.PremineLiquidityUMK
	if total != want {
		return fmt.Errorf("genesis total (allocations+validator stakes) %d umk, want %d (10,000,000 MK)", total, want)
	}
	return nil
}

// SortedValidators 验证者按地址排序，保证所有节点提议者轮转一致
func (g *Genesis) SortedValidators() []GenesisValidator {
	vs := make([]GenesisValidator, len(g.Validators))
	copy(vs, g.Validators)
	sort.Slice(vs, func(i, j int) bool { return vs[i].Address < vs[j].Address })
	return vs
}

// ProposerFor 返回某高度某轮次的提议者（轮次用于提议者掉线时换人）
func (g *Genesis) ProposerFor(height int64, round int64) GenesisValidator {
	vs := g.SortedValidators()
	n := int64(len(vs))
	return vs[((height+round)%n+n)%n]
}

func (g *Genesis) IsValidator(addr string) bool {
	for _, v := range g.Validators {
		if v.Address == addr {
			return true
		}
	}
	return false
}

// QuorumNeeded 2/3 以上投票才确认：votes*3 > total*2
func QuorumReached(votes, total int) bool {
	return total > 0 && votes*3 > total*2
}

func LoadGenesis(path string) (*Genesis, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var g Genesis
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, err
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return &g, nil
}

func (g *Genesis) Save(path string) error {
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// ---------- 交易 ----------

// 交易类型：transfer 转账（空字符串兼容旧链数据）、stake 质押、unstake 退出解绑、
// evidence 双签证据举报（免手续费）、unjail 监禁期满申请回归
const (
	TxTransfer        = "transfer"
	TxStake           = "stake"
	TxUnstake         = "unstake"
	TxEvidence        = "evidence"
	TxUnjail          = "unjail"
	TxDelegate        = "delegate"          // 委托给验证者（To=验证者地址）
	TxUndelegate      = "undelegate"        // 取消委托进入解绑期（To=验证者地址）
	TxClaim           = "claim"             // 领取收益（To=验证者地址，空=全部领取）
	TxSetCommission   = "set_commission"    // 验证者调整佣金（CommissionBps，延迟生效）
	TxRedelegate      = "redelegate"        // 转委托（SrcValidator -> To，不经解绑，冷却期防刷）
	TxSetAutoCompound = "set_auto_compound" // 开关自动复投（To=验证者，AutoCompound=开关）
)

// DoubleSignEvidence 双签证据：同一验证者在同一高度、同一轮次（round）
// 对两个不同区块哈希的混合双签（投票或提议均算）。
// 不同 round 提议/投票不同区块是正常共识流程（轮次超时换提议者、
// 节点在更高轮次改投新提议），不构成双签。签名消息（v3）绑定
// 高度+轮次+哈希，两份签名都有效、哈希不同即不可抵赖的作恶证明。
// 无 round 字段的旧格式证据一律拒绝（无法证明同轮次，防误罚诚实验证者）。
type DoubleSignEvidence struct {
	ChainID        string `json:"chain_id,omitempty"` // 空 = 测试网（兼容旧数据）
	Kind           string `json:"kind"`               // "vote" 投票双签 / "proposal" 提议双签
	Validator      string `json:"validator"`
	Height         int64  `json:"height"`
	Round          *int64 `json:"round,omitempty"` // 必填（指针区分「缺失」与 round=0）；旧格式无此字段将被拒绝
	HashA          string `json:"hash_a"`
	HashB          string `json:"hash_b"`
	PubKeyHex      string `json:"pubkey_hex"`       // 验证者 Ed25519 公钥
	MLDSAPubKeyHex string `json:"mldsa_pubkey_hex"` // 验证者 ML-DSA-44 公钥
	SigAHex        string `json:"sig_a_hex"`        // 对 HashA 的 Ed25519 签名
	MLDSASigAHex   string `json:"mldsa_sig_a_hex"`  // 对 HashA 的 ML-DSA 签名
	SigBHex        string `json:"sig_b_hex"`
	MLDSASigBHex   string `json:"mldsa_sig_b_hex"`
}

// ID 证据唯一标识（与 A/B 顺序无关）：同一验证者同一高度只罚一次
func (e *DoubleSignEvidence) ID() string {
	return fmt.Sprintf("%s|%d", e.Validator, e.Height)
}

// EffectiveChainID 空链ID按测试网处理（兼容旧链数据）；新交易/区块/投票必须显式带链ID
func EffectiveChainID(id string) string {
	if id == "" {
		return types.ChainID
	}
	return id
}

func (e *DoubleSignEvidence) signBytes(hash string) []byte {
	// v3 签名消息绑定轮次：两份签名必须同属证据所声明的 round 才验得过，
	// 跨轮次的正常提议/投票拼不成有效证据。
	if e.Kind == "proposal" {
		return []byte(fmt.Sprintf("%s|v3|block|%d|%d|%s", EffectiveChainID(e.ChainID), e.Height, *e.Round, hash))
	}
	return []byte(fmt.Sprintf("%s|v3|vote|%d|%d|%s", EffectiveChainID(e.ChainID), e.Height, *e.Round, hash))
}

// Verify 校验双签证据本身：同验证者、同高度、同轮次、哈希不同、
// 两份混合签名（v3，绑定轮次）都有效。无 round 的旧格式证据拒绝。
// 不查状态（质押是否存在、是否已罚过由状态层查）。
func (e *DoubleSignEvidence) Verify() error {
	if e.Kind != "vote" && e.Kind != "proposal" {
		return fmt.Errorf("bad evidence kind %q", e.Kind)
	}
	if e.Height <= 0 {
		return errors.New("bad evidence height")
	}
	if e.Round == nil {
		return errors.New("evidence missing round (old format rejected: cannot prove same-round double-sign)")
	}
	if *e.Round < 0 {
		return errors.New("bad evidence round")
	}
	if e.HashA == "" || e.HashB == "" || e.HashA == e.HashB {
		return errors.New("evidence hashes must differ (same hash is not double-sign)")
	}
	pub, err := hex.DecodeString(e.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("bad evidence ed25519 pubkey")
	}
	mlPub, err := hex.DecodeString(e.MLDSAPubKeyHex)
	if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
		return errors.New("missing/bad evidence mldsa pubkey: hybrid signature required")
	}
	if AddressFromPubKeys(pub, mlPub) != e.Validator {
		return errors.New("evidence validator address does not match hybrid pubkeys")
	}
	for _, side := range []struct{ hash, sigHex, mlSigHex string }{
		{e.HashA, e.SigAHex, e.MLDSASigAHex},
		{e.HashB, e.SigBHex, e.MLDSASigBHex},
	} {
		sig, err := hex.DecodeString(side.sigHex)
		if err != nil {
			return errors.New("bad evidence ed25519 signature encoding")
		}
		mlSig, err := hex.DecodeString(side.mlSigHex)
		if err != nil || len(mlSig) != mapkcrypto.MLDSASignatureSize {
			return errors.New("missing/bad evidence mldsa signature: hybrid signature required")
		}
		if !mapkcrypto.VerifyHybrid(pub, mlPub, e.signBytes(side.hash), sig, mlSig) {
			return errors.New("evidence hybrid signature verification failed (forged or wrong height)")
		}
	}
	return nil
}

type Tx struct {
	ChainID        string              `json:"chain_id,omitempty"` // 空 = 测试网（兼容旧数据）；节点按创世链ID校验，防跨链重放
	Type           string              `json:"type,omitempty"`
	Name           string              `json:"name,omitempty"` // stake 时的验证者名字（可选）
	From           string              `json:"from"`
	To             string              `json:"to,omitempty"`
	SrcValidator   string              `json:"src_validator,omitempty"` // redelegate 的源验证者（To 为目标验证者）
	AmountUMK      int64               `json:"amount_umk"`
	FeeUMK         int64               `json:"fee_umk"`
	Nonce          int64               `json:"nonce"`
	Evidence       *DoubleSignEvidence `json:"evidence,omitempty"`       // evidence 交易携带的双签证据
	CommissionBps  int64               `json:"commission_bps,omitempty"` // set_commission 的新佣金（基点）
	AutoCompound   bool                `json:"auto_compound,omitempty"`  // set_auto_compound 的开关
	PubKeyHex      string              `json:"pubkey_hex"`               // Ed25519 公钥
	SigHex         string              `json:"sig_hex"`                  // Ed25519 签名
	MLDSAPubKeyHex string              `json:"mldsa_pubkey_hex"`         // ML-DSA-44 公钥
	MLDSASigHex    string              `json:"mldsa_sig_hex"`            // ML-DSA-44 签名
}

func (tx *Tx) Kind() string {
	if tx.Type == "" {
		return TxTransfer
	}
	return tx.Type
}

func (tx *Tx) SignBytes() []byte {
	switch tx.Kind() {
	case TxStake:
		return []byte(fmt.Sprintf("%s|v2|stake|%s|%d|%d|%d|%s",
			EffectiveChainID(tx.ChainID), tx.From, tx.AmountUMK, tx.FeeUMK, tx.Nonce, tx.Name))
	case TxUnstake:
		return []byte(fmt.Sprintf("%s|v2|unstake|%s|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.FeeUMK, tx.Nonce))
	case TxUnjail:
		return []byte(fmt.Sprintf("%s|v2|unjail|%s|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.FeeUMK, tx.Nonce))
	case TxDelegate:
		return []byte(fmt.Sprintf("%s|v2|delegate|%s|%s|%d|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce))
	case TxUndelegate:
		return []byte(fmt.Sprintf("%s|v2|undelegate|%s|%s|%d|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce))
	case TxRedelegate:
		return []byte(fmt.Sprintf("%s|v2|redelegate|%s|%s|%s|%d|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.SrcValidator, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce))
	case TxSetAutoCompound:
		enabled := 0
		if tx.AutoCompound {
			enabled = 1
		}
		return []byte(fmt.Sprintf("%s|v2|set_auto_compound|%s|%s|%d|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.To, enabled, tx.FeeUMK, tx.Nonce))
	case TxClaim:
		return []byte(fmt.Sprintf("%s|v2|claim|%s|%s|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.To, tx.FeeUMK, tx.Nonce))
	case TxSetCommission:
		return []byte(fmt.Sprintf("%s|v2|set_commission|%s|%d|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.CommissionBps, tx.FeeUMK, tx.Nonce))
	case TxEvidence:
		evHash := ""
		if tx.Evidence != nil {
			raw, _ := json.Marshal(tx.Evidence)
			h := sha256.Sum256(raw)
			evHash = hex.EncodeToString(h[:])
		}
		return []byte(fmt.Sprintf("%s|v2|evidence|%s|%s|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, evHash, tx.FeeUMK, tx.Nonce))
	default: // transfer，v2 混合签名版（域分隔含版本号，旧单签交易不兼容）
		return []byte(fmt.Sprintf("%s|v2|tx|%s|%s|%d|%d|%d",
			EffectiveChainID(tx.ChainID), tx.From, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce))
	}
}

func (tx *Tx) ID() string {
	h := sha256.New()
	h.Write(tx.SignBytes())
	h.Write([]byte(tx.SigHex))
	h.Write([]byte(tx.MLDSASigHex))
	return hex.EncodeToString(h.Sum(nil))
}

// signTxWith 用混合密钥双签一笔已构造的交易
func signTxWith(key *KeyFile, tx *Tx) (*Tx, error) {
	tx.PubKeyHex = key.PubKeyHex
	tx.MLDSAPubKeyHex = key.MLDSAPubHex
	edSig, mlSig, err := key.SignHybrid(tx.SignBytes())
	if err != nil {
		return nil, err
	}
	tx.SigHex, tx.MLDSASigHex = edSig, mlSig
	return tx, nil
}

// SignTxOnChain 在指定链上签转账（签名域分隔含链ID）
func SignTxOnChain(chainID string, key *KeyFile, to string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{ChainID: chainID, Type: TxTransfer, From: key.Address, To: to, AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

func SignTx(key *KeyFile, to string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	return SignTxOnChain(types.ChainID, key, to, amountUMK, feeUMK, nonce)
}

// SignTxForChain 给已构造的交易盖链ID并双签（CLI 从节点 /status 读链ID后用）
func SignTxForChain(chainID string, key *KeyFile, tx *Tx) (*Tx, error) {
	tx.ChainID = chainID
	if tx.Evidence != nil && tx.Evidence.ChainID == "" {
		tx.Evidence.ChainID = chainID
	}
	return signTxWith(key, tx)
}

// NewUnsignedTx 构造未签名交易（配合 SignTxForChain）
func NewUnsignedTx(key *KeyFile, kind, to, name string, amountUMK, feeUMK, nonce, commissionBps int64, ev *DoubleSignEvidence) *Tx {
	return &Tx{Type: kind, Name: name, From: key.Address, To: to, AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce, CommissionBps: commissionBps, Evidence: ev}
}

// SignStakeTx 构造质押交易：锁定 amountUMK 成为验证者候选（可追加质押）
func SignStakeTx(key *KeyFile, name string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxStake, Name: name, From: key.Address, AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// SignUnstakeTx 构造退出交易：全部质押进入解绑期，期满回到可用余额
func SignUnstakeTx(key *KeyFile, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxUnstake, From: key.Address, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// SignUnjailTx 构造监禁期满申请回归交易（自签）
func SignUnjailTx(key *KeyFile, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxUnjail, From: key.Address, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// SignDelegateTx 构造委托交易：把 amountUMK 委托给验证者 validator（最低 1 MK）
func SignDelegateTx(key *KeyFile, validator string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxDelegate, From: key.Address, To: validator, AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// SignUndelegateTx 构造取消委托交易：amountUMK 进入解绑期，期满回到可用余额
func SignUndelegateTx(key *KeyFile, validator string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxUndelegate, From: key.Address, To: validator, AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// NewRedelegateTx 构造未签名转委托交易（配合 SignTxForChain）
func NewRedelegateTx(key *KeyFile, srcValidator, dstValidator string, amountUMK, feeUMK, nonce int64) *Tx {
	return &Tx{Type: TxRedelegate, From: key.Address, SrcValidator: srcValidator, To: dstValidator,
		AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce}
}

// SignRedelegateTx 构造转委托交易：委托从 srcValidator 直接转到 dstValidator，
// 不经解绑期；转入后冷却期内不得再从 dstValidator 转出（防刷）。
func SignRedelegateTx(key *KeyFile, srcValidator, dstValidator string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	return signTxWith(key, NewRedelegateTx(key, srcValidator, dstValidator, amountUMK, feeUMK, nonce))
}

// NewSetAutoCompoundTx 构造未签名自动复投开关交易（配合 SignTxForChain）
func NewSetAutoCompoundTx(key *KeyFile, validator string, enabled bool, feeUMK, nonce int64) *Tx {
	return &Tx{Type: TxSetAutoCompound, From: key.Address, To: validator, AutoCompound: enabled, FeeUMK: feeUMK, Nonce: nonce}
}

// SignSetAutoCompoundTx 构造自动复投开关交易：开启后该验证者处可领取收益
// 达到创世阈值（默认 1 MK）时，在结算块自动转为对同一验证者的新增委托。
func SignSetAutoCompoundTx(key *KeyFile, validator string, enabled bool, feeUMK, nonce int64) (*Tx, error) {
	return signTxWith(key, NewSetAutoCompoundTx(key, validator, enabled, feeUMK, nonce))
}

// SignClaimTx 构造领取收益交易：validator 为空领取全部（自有+各委托），
// 否则只领取该验证者处的收益（自己是验证者时含佣金与自质押份额）
func SignClaimTx(key *KeyFile, validator string, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxClaim, From: key.Address, To: validator, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// SignSetCommissionTx 构造佣金调整交易（延迟生效，范围 0..50%）
func SignSetCommissionTx(key *KeyFile, commissionBps, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxSetCommission, From: key.Address, CommissionBps: commissionBps, FeeUMK: feeUMK, Nonce: nonce}
	return signTxWith(key, tx)
}

// SignEvidenceTx 构造双签证据举报交易。免手续费（fee 可为 0）：防滥用靠
// 证据本身必须验签通过且同一高度只罚一次，伪造证据进不了 mempool。
// 举报人得罚没额的 10% 奖励（自己举报自己也照常）。
func SignEvidenceTx(key *KeyFile, ev *DoubleSignEvidence, feeUMK, nonce int64) (*Tx, error) {
	tx := &Tx{Type: TxEvidence, From: key.Address, FeeUMK: feeUMK, Nonce: nonce, Evidence: ev}
	return signTxWith(key, tx)
}

// VerifyBasic 校验签名、地址与公钥对应、金额与最低手续费（不查状态）
func (tx *Tx) VerifyBasic() error {
	switch tx.Kind() {
	case TxTransfer:
		if tx.AmountUMK <= 0 {
			return errors.New("amount must be > 0")
		}
		if tx.To == "" {
			return errors.New("bad recipient")
		}
	case TxStake:
		if tx.AmountUMK <= 0 {
			return errors.New("stake amount must be > 0")
		}
		if len(tx.Name) > 64 {
			return errors.New("validator name too long")
		}
	case TxUnstake, TxUnjail:
		if tx.AmountUMK != 0 {
			return errors.New("unstake/unjail amount must be 0")
		}
	case TxDelegate, TxUndelegate:
		if tx.AmountUMK <= 0 {
			return errors.New("delegate/undelegate amount must be > 0")
		}
		if tx.To == "" {
			return errors.New("bad validator address")
		}
		if tx.To == tx.From {
			return errors.New("cannot delegate to self (use stake instead)")
		}
	case TxRedelegate:
		if tx.AmountUMK <= 0 {
			return errors.New("redelegate amount must be > 0")
		}
		if tx.SrcValidator == "" || tx.To == "" {
			return errors.New("bad src/dst validator address")
		}
		if tx.SrcValidator == tx.To {
			return errors.New("cannot redelegate to the same validator")
		}
		if tx.To == tx.From {
			return errors.New("cannot redelegate to self (use stake instead)")
		}
	case TxSetAutoCompound:
		if tx.AmountUMK != 0 {
			return errors.New("set_auto_compound amount must be 0")
		}
		if tx.To == "" {
			return errors.New("bad validator address")
		}
		if tx.To == tx.From {
			return errors.New("cannot auto-compound delegation to self")
		}
	case TxClaim:
		if tx.AmountUMK != 0 {
			return errors.New("claim amount must be 0")
		}
	case TxSetCommission:
		if tx.AmountUMK != 0 {
			return errors.New("set_commission amount must be 0")
		}
		if tx.CommissionBps < 0 || tx.CommissionBps > 10000 {
			return errors.New("commission bps out of range 0..10000")
		}
	case TxEvidence:
		if tx.AmountUMK != 0 {
			return errors.New("evidence amount must be 0")
		}
		if tx.Evidence == nil {
			return errors.New("evidence tx missing evidence")
		}
		if err := tx.Evidence.Verify(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown tx type %q", tx.Type)
	}
	if tx.Kind() == TxEvidence {
		if tx.FeeUMK < 0 {
			return errors.New("bad fee")
		}
	} else if tx.FeeUMK < types.MinFeeUMK {
		return errors.New("fee below minimum 0.01 MK")
	}
	if tx.Nonce < 0 {
		return errors.New("bad nonce")
	}
	pub, err := hex.DecodeString(tx.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("bad ed25519 pubkey")
	}
	mlPub, err := hex.DecodeString(tx.MLDSAPubKeyHex)
	if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
		return errors.New("missing/bad mldsa pubkey: hybrid signature required")
	}
	if AddressFromPubKeys(pub, mlPub) != tx.From {
		return errors.New("from address does not match hybrid pubkeys")
	}
	sig, err := hex.DecodeString(tx.SigHex)
	if err != nil {
		return errors.New("bad ed25519 signature encoding")
	}
	mlSig, err := hex.DecodeString(tx.MLDSASigHex)
	if err != nil || len(mlSig) != mapkcrypto.MLDSASignatureSize {
		return errors.New("missing/bad mldsa signature: hybrid signature required")
	}
	if !mapkcrypto.VerifyHybrid(pub, mlPub, tx.SignBytes(), sig, mlSig) {
		return errors.New("hybrid signature verification failed (ed25519 + ml-dsa both required)")
	}
	return nil
}

// ---------- 区块与投票 ----------

type Block struct {
	ChainID   string `json:"chain_id,omitempty"` // 空 = 测试网（兼容旧数据）
	Height    int64  `json:"height"`
	Round     int64  `json:"round"`
	PrevHash  string `json:"prev_hash"`
	Timestamp int64  `json:"timestamp_unix"`
	Proposer  string `json:"proposer"`
	RewardUMK int64  `json:"reward_umk"`
	// PrevVoters 上一高度区块的投票者地址列表（提议者记录，含迟到投票）。
	// 离线监禁的确定性依据：所有节点以已确认区块里这份名单记账，
	// 不依赖本地观察。nil = 旧版区块（跳过离线记账）；新版提议者必须填写。
	PrevVoters       []string `json:"prev_voters,omitempty"`
	Txs              []*Tx    `json:"txs"`
	Hash             string   `json:"hash"`
	ProposerSig      string   `json:"proposer_sig_hex"`       // Ed25519 签名
	ProposerMLDSASig string   `json:"proposer_mldsa_sig_hex"` // ML-DSA-44 签名
	// Pruned 仅本地标记：该区块已按修剪策略剥离投票与提议者签名
	// （见 storage.go）。不参与 JSON/P2P 传输——网络上收到的区块
	// Pruned 恒为 false，提议者签名校验不会被对端绕过；只有本地
	// blocks.jsonl 重放时才可能为 true。
	Pruned bool `json:"-"`
}

func (b *Block) ComputeHash() string {
	prevVoters := b.PrevVoters
	if len(prevVoters) == 0 {
		prevVoters = nil // 空名单与 nil 哈希一致（JSON omitempty 往返不改变哈希）
	}
	txIDs := make([]string, len(b.Txs))
	for i, tx := range b.Txs {
		txIDs[i] = tx.ID()
	}
	// 旧测试网区块无 chain_id 字段，哈希保持旧算法可重放；
	// 带 chain_id 的区块（主网）把链ID纳入哈希，防跨链搬运。
	var payload []byte
	if b.ChainID == "" {
		payload, _ = json.Marshal(struct {
			Height     int64
			Round      int64
			PrevHash   string
			Timestamp  int64
			Proposer   string
			RewardUMK  int64
			PrevVoters []string
			TxIDs      []string
		}{b.Height, b.Round, b.PrevHash, b.Timestamp, b.Proposer, b.RewardUMK, prevVoters, txIDs})
	} else {
		payload, _ = json.Marshal(struct {
			ChainID    string
			Height     int64
			Round      int64
			PrevHash   string
			Timestamp  int64
			Proposer   string
			RewardUMK  int64
			PrevVoters []string
			TxIDs      []string
		}{b.ChainID, b.Height, b.Round, b.PrevHash, b.Timestamp, b.Proposer, b.RewardUMK, prevVoters, txIDs})
	}
	h := sha256.Sum256(payload)
	return hex.EncodeToString(h[:])
}

// SignBytes 提议签名消息（v3，绑定轮次）：同高度同轮次签两个不同
// 区块才构成双签证据；跨轮次提议不同区块是正常流程。
func (b *Block) SignBytes() []byte {
	return []byte(fmt.Sprintf("%s|v3|block|%d|%d|%s", EffectiveChainID(b.ChainID), b.Height, b.Round, b.Hash))
}

// legacySignBytes v2 提议签名消息（不绑轮次），仅供重放旧链已确认区块时
// 兼容验签；新提议一律 v3，旧签名拼不出有效双签证据。
func (b *Block) legacySignBytes() []byte {
	return []byte(fmt.Sprintf("%s|v2|block|%d|%s", EffectiveChainID(b.ChainID), b.Height, b.Hash))
}

type Vote struct {
	ChainID        string `json:"chain_id,omitempty"` // 空 = 测试网（兼容旧数据）
	Height         int64  `json:"height"`
	Round          int64  `json:"round"` // 投票所属轮次；节点可在更高轮次改投（旧数据无此字段=0）
	BlockHash      string `json:"block_hash"`
	Voter          string `json:"voter"`
	PubKeyHex      string `json:"pubkey_hex"`
	SigHex         string `json:"sig_hex"`
	MLDSAPubKeyHex string `json:"mldsa_pubkey_hex"`
	MLDSASigHex    string `json:"mldsa_sig_hex"`
}

// SignBytes 投票签名消息（v3，绑定轮次）：同高度同轮次投两个不同
// 哈希才构成双签；更高轮次改投新提议是正常共识行为。
func (v *Vote) SignBytes() []byte {
	return []byte(fmt.Sprintf("%s|v3|vote|%d|%d|%s", EffectiveChainID(v.ChainID), v.Height, v.Round, v.BlockHash))
}

// legacySignBytes v2 投票签名消息（不绑轮次），仅供重放旧链已确认
// 区块的投票兼容验签；新投票一律 v3，旧签名拼不出有效双签证据，
// 也不能用于轮次追赶（round 未被签名绑定）。
func (v *Vote) legacySignBytes() []byte {
	return []byte(fmt.Sprintf("%s|v2|vote|%d|%s", EffectiveChainID(v.ChainID), v.Height, v.BlockHash))
}

// ProposerForSet 在给定验证者集（按地址排序）中轮转选提议者
func ProposerForSet(set []GenesisValidator, height, round int64) GenesisValidator {
	sorted := make([]GenesisValidator, len(set))
	copy(sorted, set)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Address < sorted[j].Address })
	n := int64(len(sorted))
	return sorted[((height+round)%n+n)%n]
}

func SetContains(set []GenesisValidator, addr string) bool {
	for _, v := range set {
		if v.Address == addr {
			return true
		}
	}
	return false
}

func (v *Vote) Verify(set []GenesisValidator) error {
	var entry *GenesisValidator
	for i := range set {
		if set[i].Address == v.Voter {
			entry = &set[i]
			break
		}
	}
	if entry == nil {
		return errors.New("voter is not in the validator set for this height")
	}
	if v.PubKeyHex != entry.PubKeyHex || v.MLDSAPubKeyHex != entry.MLDSAPubHex {
		return errors.New("voter hybrid pubkeys do not match validator set entry")
	}
	pub, err := hex.DecodeString(v.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("bad voter ed25519 pubkey")
	}
	mlPub, err := hex.DecodeString(v.MLDSAPubKeyHex)
	if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
		return errors.New("missing/bad voter mldsa pubkey: hybrid signature required")
	}
	if AddressFromPubKeys(pub, mlPub) != v.Voter {
		return errors.New("voter address/hybrid pubkeys mismatch")
	}
	sig, err := hex.DecodeString(v.SigHex)
	if err != nil {
		return errors.New("bad vote ed25519 signature encoding")
	}
	mlSig, err := hex.DecodeString(v.MLDSASigHex)
	if err != nil || len(mlSig) != mapkcrypto.MLDSASignatureSize {
		return errors.New("missing/bad vote mldsa signature: hybrid signature required")
	}
	if mapkcrypto.VerifyHybrid(pub, mlPub, v.SignBytes(), sig, mlSig) {
		return nil
	}
	// 旧链已确认区块的投票是 v2 签名（round 未绑定、字段缺失=0），
	// 重放时兼容接受；round>0 的投票必须 v3 验签，防伪造高轮次。
	if v.Round == 0 && mapkcrypto.VerifyHybrid(pub, mlPub, v.legacySignBytes(), sig, mlSig) {
		return nil
	}
	return errors.New("vote hybrid signature verification failed")
}

// VerifyRoundBound 校验投票的 v3 签名确把 Round 绑进签名消息
// （轮次追赶采纳对端 round 前必须过此关，旧 v2 投票不算）。
func (v *Vote) VerifyRoundBound(set []GenesisValidator) bool {
	if v.Round < 0 {
		return false
	}
	var entry *GenesisValidator
	for i := range set {
		if set[i].Address == v.Voter {
			entry = &set[i]
			break
		}
	}
	if entry == nil || v.PubKeyHex != entry.PubKeyHex || v.MLDSAPubKeyHex != entry.MLDSAPubHex {
		return false
	}
	pub, err := hex.DecodeString(v.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	mlPub, err := hex.DecodeString(v.MLDSAPubKeyHex)
	if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
		return false
	}
	sig, err := hex.DecodeString(v.SigHex)
	if err != nil {
		return false
	}
	mlSig, err := hex.DecodeString(v.MLDSASigHex)
	if err != nil || len(mlSig) != mapkcrypto.MLDSASignatureSize {
		return false
	}
	return mapkcrypto.VerifyHybrid(pub, mlPub, v.SignBytes(), sig, mlSig)
}

type CommittedBlock struct {
	Block *Block  `json:"block"`
	Votes []*Vote `json:"votes"`
}

// ValidateBlockStructure 校验提议者、奖励、哈希与提议者签名（不查状态）
// set 为该高度生效的验证者集；chainID 为本链创世链ID，区块/交易链ID不符即拒绝（防跨链重放）
func ValidateBlockStructure(chainID string, set []GenesisValidator, b *Block) error {
	if EffectiveChainID(b.ChainID) != EffectiveChainID(chainID) {
		return fmt.Errorf("block chain_id %q does not match this chain %q", EffectiveChainID(b.ChainID), EffectiveChainID(chainID))
	}
	if b.Height <= 0 {
		return errors.New("bad height")
	}
	if len(set) == 0 {
		return errors.New("empty validator set")
	}
	proposer := ProposerForSet(set, b.Height, b.Round)
	if b.Proposer != proposer.Address {
		return fmt.Errorf("wrong proposer for height %d round %d", b.Height, b.Round)
	}
	if b.RewardUMK != keeper.BlockReward(b.Height) {
		return errors.New("wrong block reward")
	}
	if b.ComputeHash() != b.Hash {
		return errors.New("block hash mismatch")
	}
	for i := 1; i < len(b.PrevVoters); i++ {
		if b.PrevVoters[i-1] >= b.PrevVoters[i] {
			return errors.New("prev_voters must be sorted and unique")
		}
	}
	// 修剪过的本地区块已剥离提议者签名：跳过签名校验，但哈希链、
	// 提议者轮转、奖励、prev_voters 与交易签名仍逐项校验（见上/下）。
	// Pruned 不经网络传输，对端无法借此绕过签名校验。
	if !b.Pruned {
		pub, err := hex.DecodeString(proposer.PubKeyHex)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return errors.New("bad proposer ed25519 pubkey in validator set")
		}
		mlPub, err := hex.DecodeString(proposer.MLDSAPubHex)
		if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
			return errors.New("bad proposer mldsa pubkey in validator set")
		}
		sig, err := hex.DecodeString(b.ProposerSig)
		if err != nil {
			return errors.New("bad proposer ed25519 signature encoding")
		}
		mlSig, err := hex.DecodeString(b.ProposerMLDSASig)
		if err != nil || len(mlSig) != mapkcrypto.MLDSASignatureSize {
			return errors.New("missing/bad proposer mldsa signature: hybrid signature required")
		}
		// 新提议 v3 签名（绑轮次）；旧链已确认区块 v2 签名重放兼容。
		// 注意：v2 签名拼不出双签证据（证据只认 v3），兼容不引入误罚。
		if !mapkcrypto.VerifyHybrid(pub, mlPub, b.SignBytes(), sig, mlSig) &&
			!mapkcrypto.VerifyHybrid(pub, mlPub, b.legacySignBytes(), sig, mlSig) {
			return errors.New("proposer hybrid signature verification failed")
		}
	}
	for _, tx := range b.Txs {
		if EffectiveChainID(tx.ChainID) != EffectiveChainID(chainID) {
			return fmt.Errorf("tx %s chain_id %q does not match this chain %q (cross-chain replay rejected)", tx.ID()[:8], EffectiveChainID(tx.ChainID), EffectiveChainID(chainID))
		}
		if tx.Evidence != nil && EffectiveChainID(tx.Evidence.ChainID) != EffectiveChainID(chainID) {
			return fmt.Errorf("tx %s evidence chain_id mismatch", tx.ID()[:8])
		}
		if err := tx.VerifyBasic(); err != nil {
			return fmt.Errorf("tx %s: %w", tx.ID()[:8], err)
		}
	}
	return nil
}

// ValidateVotes 校验投票集合达到 2/3 以上且无重复投票者（set 为该高度生效集）
func ValidateVotes(chainID string, set []GenesisValidator, b *Block, votes []*Vote) error {
	if b.Pruned {
		return fmt.Errorf("block %d is pruned (votes stripped): cannot validate quorum, sync from an archive node (--prune-keep-blocks 0)", b.Height)
	}
	seen := map[string]bool{}
	for _, v := range votes {
		if EffectiveChainID(v.ChainID) != EffectiveChainID(chainID) {
			return fmt.Errorf("vote chain_id %q does not match this chain %q", EffectiveChainID(v.ChainID), EffectiveChainID(chainID))
		}
		if v.Height != b.Height || v.BlockHash != b.Hash {
			return errors.New("vote does not match block")
		}
		if seen[v.Voter] {
			return errors.New("duplicate vote")
		}
		seen[v.Voter] = true
		if err := v.Verify(set); err != nil {
			return err
		}
	}
	if !QuorumReached(len(votes), len(set)) {
		return fmt.Errorf("votes %d/%d below 2/3 quorum", len(votes), len(set))
	}
	return nil
}
