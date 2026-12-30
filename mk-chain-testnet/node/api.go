package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// HTTP API（无鉴权，带按 IP 限流与请求体上限；钱包/区块浏览器使用，
// 公开部署仍建议走反向代理做 TLS 与更细粒度防护）：
//
//	GET  /status              链状态：高度/最新哈希/验证者数/累计发行/已销毁
//	GET  /blocks?limit=20     最新区块列表（新→旧，limit 上限 100）
//	GET  /block?height=N      按高度查区块详情（含交易与投票）
//	GET  /validators          验证者列表
//	GET  /account?address=    按地址查余额 + nonce
//	GET  /tx?id=              按交易 ID 查状态（mempool / 已确认及所在高度）
//	POST /tx                  提交已签名交易 JSON
//
// 全部端点带 CORS 头，方便钱包/浏览器网页跨域调用。

// ---- API 限流：按 IP 令牌桶，读接口与 POST /tx 分开额度 ----
// 读：突发 120、回填 5/秒（300/分钟，钱包/浏览器 2 秒轮询绰绰有余）；
// 写（POST /tx）：突发 20、回填 0.5/秒（30/分钟，防刷交易验签 CPU）。
// 注意：经反向代理时 RemoteAddr 是代理 IP，全站共用一桶——
// 公开部署应在代理层按真实 IP 限流或透传后另行配置。
type ipBucket struct {
	tokens float64
	last   time.Time
}

type ipRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*ipBucket
	burst   float64
	refill  float64 // 每秒回填令牌数
}

func newIPRateLimiter(burst, refillPerSec float64) *ipRateLimiter {
	return &ipRateLimiter{buckets: map[string]*ipBucket{}, burst: burst, refill: refillPerSec}
}

func (l *ipRateLimiter) allow(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// 顺带清理长期不活跃的桶，防 map 无限增长
	if len(l.buckets) > 10000 {
		for k, b := range l.buckets {
			if now.Sub(b.last) > 10*time.Minute {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[ip]
	if !ok {
		b = &ipBucket{tokens: l.burst, last: now}
		l.buckets[ip] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.refill
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// maxTxBodyBytes POST /tx 请求体上限：一笔混合双签交易约 8KB，
// 证据交易约 15KB，64KB 足够且能挡住超大请求体。
const maxTxBodyBytes = 64 << 10

func (n *Node) apiHandler() http.Handler {
	readLimiter := newIPRateLimiter(120, 5)
	writeLimiter := newIPRateLimiter(20, 0.5)
	mux := http.NewServeMux()
	mux.HandleFunc("/status", n.handleStatus)
	mux.HandleFunc("/blocks", n.handleBlocks)
	mux.HandleFunc("/block", n.handleBlock)
	mux.HandleFunc("/validators", n.handleValidators)
	mux.HandleFunc("/account", n.handleAccount)
	mux.HandleFunc("/tx", n.handleTx)
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limiter := readLimiter
		if r.Method == http.MethodPost {
			limiter = writeLimiter
		}
		if !limiter.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "rate limit exceeded, slow down", http.StatusTooManyRequests)
			return
		}
		mux.ServeHTTP(w, r)
	})
	return corsMiddleware(limited)
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// formatMK 把 umk 格式化成 MK 字符串（6 位小数，去尾零），避免前端浮点误差
func formatMK(umk int64) string {
	neg := umk < 0
	if neg {
		umk = -umk
	}
	whole := umk / 1_000_000
	frac := umk % 1_000_000
	s := fmt.Sprintf("%d", whole)
	if frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	if neg {
		s = "-" + s
	}
	return s
}

func (n *Node) proposerName(addr string) string {
	for _, v := range n.cfg.Genesis.Validators {
		if v.Address == addr {
			return v.Name
		}
	}
	if st, ok := n.state.Stakes[addr]; ok {
		return st.Name
	}
	return ""
}

// proposerNameLocked 同 proposerName，调用方已持 n.mu
func (n *Node) proposerNameLocked(addr string) string {
	return n.proposerName(addr)
}

type txView struct {
	TxID string `json:"tx_id"`
	*Tx
}

type blockSummary struct {
	Height       int64  `json:"height"`
	Round        int64  `json:"round"`
	PrevHash     string `json:"prev_hash"`
	Timestamp    int64  `json:"timestamp_unix"`
	Proposer     string `json:"proposer"`
	ProposerName string `json:"proposer_name"`
	RewardUMK    int64  `json:"reward_umk"`
	RewardMK     string `json:"reward_mk"`
	TxCount      int    `json:"tx_count"`
	Hash         string `json:"hash"`
	VoteCount    int    `json:"vote_count"`
}

func (n *Node) summarize(cb *CommittedBlock) blockSummary {
	b := cb.Block
	return blockSummary{
		Height: b.Height, Round: b.Round, PrevHash: b.PrevHash,
		Timestamp: b.Timestamp, Proposer: b.Proposer,
		ProposerName: n.proposerName(b.Proposer),
		RewardUMK:    b.RewardUMK, RewardMK: formatMK(b.RewardUMK),
		TxCount: len(b.Txs), Hash: b.Hash, VoteCount: len(cb.Votes),
	}
}

func (n *Node) handleStatus(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	activeSet := n.state.ValidatorSetFor(n.state.Height + 1)
	candidates, unbonding, jailed := 0, 0, 0
	for addr, st := range n.state.Stakes {
		if st.Jailed {
			jailed++
		}
		if st.Unbonding {
			unbonding++
		} else if st.AmountUMK >= types.ValidatorMinStakeUMK && !SetContains(activeSet, addr) {
			candidates++
		}
	}
	writeJSON(w, map[string]any{
		"chain_id": n.cfg.Genesis.ChainID, "chain_name": n.cfg.Genesis.ChainName,
		"node": n.cfg.Key.Name, "address": n.ID(),
		"validator": SetContains(activeSet, n.ID()), "height": n.state.Height, "last_hash": n.state.LastHash,
		"round":      n.round, // 当前高度共识轮次（停滞排查：round 持续攀升 = quorum 不足）
		"validators": len(activeSet), "candidates": candidates, "unbonding": unbonding, "jailed": jailed,
		"unbonding_blocks": n.state.UnbondingBlocks, "valset_delay_blocks": n.state.ValSetDelayBlocks,
		"peers":             len(n.peers),
		"mempool":           len(n.mempool),
		"total_issued_umk":  n.state.TotalIssuedUMK,
		"total_issued_mk":   formatMK(n.state.TotalIssuedUMK),
		"total_burned_umk":  n.state.TotalBurnedUMK,
		"total_burned_mk":   formatMK(n.state.TotalBurnedUMK),
		"total_slashed_umk": n.state.TotalSlashedUMK,
		"total_slashed_mk":  formatMK(n.state.TotalSlashedUMK),
		"slashing": map[string]any{
			"double_sign_bps": n.state.SlashDoubleSignBps, "reporter_reward_bps": n.state.SlashReporterRewardBps,
			"downtime_window_blocks": n.state.DowntimeWindowBlocks, "downtime_miss_threshold_bps": n.state.DowntimeMissThresholdBps,
			"jail_blocks": n.state.JailBlocks,
		},
		"total_delegated_umk": n.state.TotalDelegatedUMK,
		"total_delegated_mk":  formatMK(n.state.TotalDelegatedUMK),
		"delegation": map[string]any{
			"min_delegation_umk": n.state.MinDelegationUMK, "default_commission_bps": n.state.DefaultCommissionBps,
			"max_commission_bps": n.state.MaxCommissionBps, "commission_delay_blocks": n.state.CommissionDelayBlocks,
			"redelegate_cooldown_blocks":    n.state.RedelegateCooldownBlocks,
			"auto_compound_min_umk":         n.state.AutoCompoundMinUMK,
			"auto_compound_interval_blocks": n.state.AutoCompoundInterval,
			"auto_compound_max_per_block":   n.state.AutoCompoundMaxPerBlock,
		},
		"block_time_seconds": types.BlockTimeSeconds,
		"min_fee_umk":        types.MinFeeUMK, // 激活前最低费（兼容旧客户端）
		// 浮动基础费：base_fee_umk 为下一块基础费（激活前为初始值预览），
		// required_min_fee_umk 为下一块实际最低手续费，钱包/CLI 按此出价
		"fee_upgrade_height":   types.FeeUpgradeHeight,
		"base_fee_umk":         n.state.CurrentBaseFee(),
		"base_fee_mk":          formatMK(n.state.CurrentBaseFee()),
		"required_min_fee_umk": n.state.RequiredMinFee(n.state.Height + 1),
		// 磁盘修剪状态：prune_keep_blocks=0 为归档节点；
		// earliest_full_height 之前区块已剥离投票/签名，不能供完整同步
		"prune_keep_blocks":    n.cfg.PruneKeepBlocks,
		"earliest_full_height": EarliestFullHeight(n.blocks),
	})
}

func (n *Node) handleBlocks(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if s := r.URL.Query().Get("limit"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 100 {
		limit = 100
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	blocks := make([]blockSummary, 0, limit)
	for i := len(n.blocks) - 1; i >= 0 && len(blocks) < limit; i-- {
		blocks = append(blocks, n.summarize(n.blocks[i]))
	}
	writeJSON(w, map[string]any{"height": n.state.Height, "blocks": blocks})
}

func (n *Node) handleBlock(w http.ResponseWriter, r *http.Request) {
	h, err := strconv.ParseInt(r.URL.Query().Get("height"), 10, 64)
	if err != nil || h <= 0 {
		http.Error(w, "bad height", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, cb := range n.blocks {
		if cb.Block.Height == h {
			txs := make([]txView, 0, len(cb.Block.Txs))
			for _, tx := range cb.Block.Txs {
				txs = append(txs, txView{TxID: tx.ID(), Tx: tx})
			}
			writeJSON(w, map[string]any{
				"block": map[string]any{
					"height": cb.Block.Height, "round": cb.Block.Round,
					"prev_hash": cb.Block.PrevHash, "timestamp_unix": cb.Block.Timestamp,
					"proposer": cb.Block.Proposer, "proposer_name": n.proposerName(cb.Block.Proposer),
					"reward_umk": cb.Block.RewardUMK, "reward_mk": formatMK(cb.Block.RewardUMK),
					"tx_count": len(txs), "txs": txs,
					"hash": cb.Block.Hash, "proposer_sig_hex": cb.Block.ProposerSig, "proposer_mldsa_sig_hex": cb.Block.ProposerMLDSASig,
					"pruned": cb.Block.Pruned, // true = 投票/提议签名已按修剪策略剥离
				},
				"votes": cb.Votes, "vote_count": len(cb.Votes),
			})
			return
		}
	}
	http.Error(w, "block not found", http.StatusNotFound)
}

func (n *Node) handleValidators(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	type valView struct {
		Name            string `json:"name"`
		Address         string `json:"address"`
		PubKeyHex       string `json:"pubkey_hex"`
		MLDSAPubHex     string `json:"mldsa_pubkey_hex"`
		StakeUMK        int64  `json:"stake_umk"`
		StakeMK         string `json:"stake_mk"`
		BalanceUMK      int64  `json:"balance_umk"`
		BalanceMK       string `json:"balance_mk"`
		Status          string `json:"status"` // active 活跃 / candidate 候选等待 / staking 质押未达门槛 / unbonding 解绑中 / jailed 监禁中
		UnbondEndHeight int64  `json:"unbond_end_height,omitempty"`
		JailEndHeight   int64  `json:"jail_end_height,omitempty"`
		TotalSlashedUMK int64  `json:"total_slashed_umk,omitempty"`
		TotalSlashedMK  string `json:"total_slashed_mk,omitempty"`
		Tombstoned      bool   `json:"tombstoned,omitempty"`
		SignedBlocks    int64  `json:"signed_blocks,omitempty"`
		MissedBlocks    int64  `json:"missed_blocks,omitempty"`
		// 委托质押
		DelegatedTotalUMK         int64  `json:"delegated_total_umk"`
		DelegatedTotalMK          string `json:"delegated_total_mk"`
		TotalWeightUMK            int64  `json:"total_weight_umk"`
		TotalWeightMK             string `json:"total_weight_mk"`
		DelegatorCount            int    `json:"delegator_count"`
		CommissionBps             int64  `json:"commission_bps"`
		PendingCommissionBps      int64  `json:"pending_commission_bps,omitempty"`
		CommissionEffectiveHeight int64  `json:"commission_effective_height,omitempty"`
		RewardUMK                 int64  `json:"reward_umk,omitempty"`
		RewardMK                  string `json:"reward_mk,omitempty"`
	}
	view := func(addr string, st *StakeInfo, status string) valView {
		bal := n.state.Balances[addr]
		return valView{
			Name: st.Name, Address: addr, PubKeyHex: st.PubKeyHex, MLDSAPubHex: st.MLDSAPubHex,
			StakeUMK: st.AmountUMK, StakeMK: formatMK(st.AmountUMK),
			BalanceUMK: bal, BalanceMK: formatMK(bal),
			Status: status, UnbondEndHeight: st.UnbondEndHeight, JailEndHeight: st.JailEndHeight,
			TotalSlashedUMK: st.TotalSlashedUMK, TotalSlashedMK: formatMK(st.TotalSlashedUMK),
			Tombstoned:   n.state.Tombstoned[addr],
			SignedBlocks: st.SignedBlocks, MissedBlocks: st.MissedBlocks,
			DelegatedTotalUMK:         n.state.DelegatedTotal(addr),
			DelegatedTotalMK:          formatMK(n.state.DelegatedTotal(addr)),
			TotalWeightUMK:            n.state.TotalWeight(addr),
			TotalWeightMK:             formatMK(n.state.TotalWeight(addr)),
			DelegatorCount:            n.state.DelegatorCount(addr),
			CommissionBps:             st.CommissionBps,
			PendingCommissionBps:      st.PendingCommissionBps,
			CommissionEffectiveHeight: st.CommissionEffectiveHeight,
			RewardUMK:                 st.RewardUMK,
			RewardMK:                  formatMK(st.RewardUMK),
		}
	}
	// 活跃集 = 下一高度生效集。监禁/解绑中的验证者在集变更延迟期内
	// 可能仍在活跃集里，状态优先显示 jailed/unbonding 并单列。
	activeSet := n.state.ValidatorSetFor(n.state.Height + 1)
	active := []valView{}
	candidates := []valView{}
	unbonding := []valView{}
	jailed := []valView{}
	seen := map[string]bool{}
	for _, v := range activeSet {
		st := n.state.Stakes[v.Address]
		if st == nil {
			st = &StakeInfo{AmountUMK: v.StakeUMK, PubKeyHex: v.PubKeyHex, MLDSAPubHex: v.MLDSAPubHex, Name: v.Name}
		}
		seen[v.Address] = true
		switch {
		case st.Jailed:
			jailed = append(jailed, view(v.Address, st, "jailed"))
		case st.Unbonding:
			unbonding = append(unbonding, view(v.Address, st, "unbonding"))
		default:
			active = append(active, view(v.Address, st, "active"))
		}
	}
	for addr, st := range n.state.Stakes {
		if seen[addr] {
			continue
		}
		switch {
		case st.Jailed:
			jailed = append(jailed, view(addr, st, "jailed"))
		case st.Unbonding:
			unbonding = append(unbonding, view(addr, st, "unbonding"))
		case st.AmountUMK >= types.ValidatorMinStakeUMK:
			candidates = append(candidates, view(addr, st, "candidate"))
		default:
			candidates = append(candidates, view(addr, st, "staking"))
		}
	}
	sortViews := func(vs []valView) {
		for i := 1; i < len(vs); i++ {
			for j := i; j > 0 && vs[j].TotalWeightUMK > vs[j-1].TotalWeightUMK; j-- {
				vs[j], vs[j-1] = vs[j-1], vs[j]
			}
		}
	}
	sortViews(candidates)
	sortViews(unbonding)
	sortViews(jailed)
	tombstoned := []string{}
	for addr := range n.state.Tombstoned {
		tombstoned = append(tombstoned, addr)
	}
	// 待生效的集变更
	var pending []map[string]any
	for _, p := range n.state.PendingSets {
		if p.EffectiveHeight > n.state.Height+1 {
			pending = append(pending, map[string]any{
				"effective_height": p.EffectiveHeight, "validators": len(p.Validators),
			})
		}
	}
	total := len(activeSet)
	writeJSON(w, map[string]any{
		"validators": active, "count": total,
		"candidates": candidates, "unbonding": unbonding, "jailed": jailed,
		"tombstoned":          tombstoned,
		"total_slashed_umk":   n.state.TotalSlashedUMK,
		"total_slashed_mk":    formatMK(n.state.TotalSlashedUMK),
		"pending_valsets":     pending,
		"quorum_needed":       total*2/3 + 1, // votes*3 > total*2 的最小票数
		"min_stake_mk":        formatMK(types.ValidatorMinStakeUMK),
		"max_validators":      types.MaxValidators,
		"unbonding_blocks":    n.state.UnbondingBlocks,
		"valset_delay_blocks": n.state.ValSetDelayBlocks,
		"slashing": map[string]any{
			"double_sign_bps": n.state.SlashDoubleSignBps, "reporter_reward_bps": n.state.SlashReporterRewardBps,
			"downtime_window_blocks": n.state.DowntimeWindowBlocks, "downtime_miss_threshold_bps": n.state.DowntimeMissThresholdBps,
			"jail_blocks": n.state.JailBlocks,
		},
		"total_delegated_umk": n.state.TotalDelegatedUMK,
		"total_delegated_mk":  formatMK(n.state.TotalDelegatedUMK),
		"delegation": map[string]any{
			"min_delegation_umk": n.state.MinDelegationUMK, "default_commission_bps": n.state.DefaultCommissionBps,
			"max_commission_bps": n.state.MaxCommissionBps, "commission_delay_blocks": n.state.CommissionDelayBlocks,
		},
	})
}

func (n *Node) handleAccount(w http.ResponseWriter, r *http.Request) {
	addr := r.URL.Query().Get("address")
	if addr == "" {
		http.Error(w, "address required", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	bal, nonce := n.state.Balances[addr], n.state.Nonces[addr]
	resp := map[string]any{
		"address": addr, "balance_umk": bal, "balance_mk": formatMK(bal), "nonce": nonce,
		"stake_umk": int64(0), "stake_mk": "0", "validator_status": "none",
	}
	resp["tombstoned"] = n.state.Tombstoned[addr]
	// 委托明细 + 可领取收益
	type delView struct {
		Validator       string `json:"validator"`
		ValidatorName   string `json:"validator_name,omitempty"`
		AmountUMK       int64  `json:"amount_umk"`
		AmountMK        string `json:"amount_mk"`
		RewardUMK       int64  `json:"reward_umk"`
		RewardMK        string `json:"reward_mk"`
		TotalSlashedUMK int64  `json:"total_slashed_umk,omitempty"`
		CommissionBps   int64  `json:"commission_bps,omitempty"`
		AutoCompound    bool   `json:"auto_compound"`
	}
	delegations := []delView{}
	var totalDelegated int64
	for val, m := range n.state.Delegations {
		del := m[addr]
		if del == nil || (del.AmountUMK == 0 && del.RewardUMK == 0) {
			continue
		}
		dv := delView{Validator: val, AmountUMK: del.AmountUMK, AmountMK: formatMK(del.AmountUMK),
			RewardUMK: del.RewardUMK, RewardMK: formatMK(del.RewardUMK), TotalSlashedUMK: del.TotalSlashedUMK,
			AutoCompound: del.AutoCompound}
		if vst, ok := n.state.Stakes[val]; ok {
			dv.ValidatorName = vst.Name
			dv.CommissionBps = vst.CommissionBps
		}
		delegations = append(delegations, dv)
		totalDelegated += del.AmountUMK
	}
	for i := 1; i < len(delegations); i++ {
		for j := i; j > 0 && delegations[j].AmountUMK > delegations[j-1].AmountUMK; j-- {
			delegations[j], delegations[j-1] = delegations[j-1], delegations[j]
		}
	}
	resp["delegations"] = delegations
	resp["total_delegated_umk"] = totalDelegated
	resp["total_delegated_mk"] = formatMK(totalDelegated)
	claimable := n.state.ClaimableReward(addr, "")
	resp["claimable_reward_umk"] = claimable
	resp["claimable_reward_mk"] = formatMK(claimable)
	type unbView struct {
		Validator string `json:"validator"`
		AmountUMK int64  `json:"amount_umk"`
		AmountMK  string `json:"amount_mk"`
		EndHeight int64  `json:"end_height"`
	}
	unbondingDels := []unbView{}
	for _, e := range n.state.UnbondingDelegations[addr] {
		unbondingDels = append(unbondingDels, unbView{e.Validator, e.AmountUMK, formatMK(e.AmountUMK), e.EndHeight})
	}
	resp["unbonding_delegations"] = unbondingDels
	type lockView struct {
		Validator string `json:"validator"`
		EndHeight int64  `json:"cooldown_end_height"`
	}
	locks := []lockView{}
	for val, end := range n.state.RedelegationLocks[addr] {
		if end > n.state.Height {
			locks = append(locks, lockView{val, end})
		}
	}
	resp["redelegation_locks"] = locks
	resp["redelegate_cooldown_blocks"] = n.state.RedelegateCooldownBlocks
	resp["auto_compound_min_umk"] = n.state.AutoCompoundMinUMK
	resp["auto_compound_interval_blocks"] = n.state.AutoCompoundInterval
	if st, ok := n.state.Stakes[addr]; ok {
		resp["stake_umk"] = st.AmountUMK
		resp["stake_mk"] = formatMK(st.AmountUMK)
		resp["validator_name"] = st.Name
		resp["total_slashed_umk"] = st.TotalSlashedUMK
		resp["total_slashed_mk"] = formatMK(st.TotalSlashedUMK)
		resp["signed_blocks"] = st.SignedBlocks
		resp["missed_blocks"] = st.MissedBlocks
		resp["commission_bps"] = st.CommissionBps
		resp["pending_commission_bps"] = st.PendingCommissionBps
		resp["commission_effective_height"] = st.CommissionEffectiveHeight
		resp["delegated_total_umk"] = n.state.DelegatedTotal(addr)
		resp["delegated_total_mk"] = formatMK(n.state.DelegatedTotal(addr))
		resp["total_weight_umk"] = n.state.TotalWeight(addr)
		resp["total_weight_mk"] = formatMK(n.state.TotalWeight(addr))
		resp["delegator_count"] = n.state.DelegatorCount(addr)
		resp["validator_reward_umk"] = st.RewardUMK
		resp["validator_reward_mk"] = formatMK(st.RewardUMK)
		switch {
		case st.Jailed:
			resp["validator_status"] = "jailed"
			resp["jail_end_height"] = st.JailEndHeight
		case st.Unbonding:
			resp["validator_status"] = "unbonding"
			resp["unbond_end_height"] = st.UnbondEndHeight
		case SetContains(n.state.ValidatorSetFor(n.state.Height+1), addr):
			resp["validator_status"] = "active"
		case st.AmountUMK >= types.ValidatorMinStakeUMK:
			resp["validator_status"] = "candidate"
		default:
			resp["validator_status"] = "staking"
		}
	}
	writeJSON(w, resp)
}

func (n *Node) handleTx(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var tx Tx
		r.Body = http.MaxBytesReader(w, r.Body, maxTxBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "request body too large (max 64KB)", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := n.SubmitTx(&tx); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"tx_id": tx.ID(), "status": "in mempool"})
	case http.MethodGet:
		id := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("id")))
		if id == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		if tx, ok := n.mempool[id]; ok {
			writeJSON(w, map[string]any{
				"tx_id": id, "status": "in mempool", "height": nil,
				"tx": txView{TxID: id, Tx: tx},
			})
			return
		}
		if e, ok := n.txIndex[id]; ok {
			writeJSON(w, map[string]any{
				"tx_id": id, "status": "confirmed", "height": e.height,
				"tx": txView{TxID: id, Tx: e.tx},
			})
			return
		}
		// 兜底全量扫描（索引异常时仍可查，并回填索引）
		for _, cb := range n.blocks {
			for _, tx := range cb.Block.Txs {
				if tx.ID() == id {
					n.txIndex[id] = &txIndexEntry{height: cb.Block.Height, tx: tx}
					writeJSON(w, map[string]any{
						"tx_id": id, "status": "confirmed", "height": cb.Block.Height,
						"tx": txView{TxID: id, Tx: tx},
					})
					return
				}
			}
		}
		http.Error(w, "tx not found", http.StatusNotFound)
	default:
		http.Error(w, "GET or POST only", http.StatusMethodNotAllowed)
	}
}
