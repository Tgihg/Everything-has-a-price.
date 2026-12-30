package node

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"

	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

// StakeInfo 一个账户的质押状态。质押币从可用余额锁定，不计入 Balances。
type StakeInfo struct {
	AmountUMK       int64  `json:"amount_umk"`
	PubKeyHex       string `json:"pubkey_hex"`
	MLDSAPubHex     string `json:"mldsa_pubkey_hex"`
	Name            string `json:"name,omitempty"`
	Unbonding       bool   `json:"unbonding,omitempty"`         // 已申请退出，解绑期内不参与出块/投票
	UnbondEndHeight int64  `json:"unbond_end_height,omitempty"` // 到达该高度质押币回到可用余额
	Jailed          bool   `json:"jailed,omitempty"`            // 离线监禁中，不参与出块/投票
	JailEndHeight   int64  `json:"jail_end_height,omitempty"`   // 到达该高度可 unjail 申请回归
	TotalSlashedUMK int64  `json:"total_slashed_umk,omitempty"` // 累计被罚没额
	SignedBlocks    int64  `json:"signed_blocks,omitempty"`     // 累计投票块数（离线记账）
	MissedBlocks    int64  `json:"missed_blocks,omitempty"`     // 累计错过投票块数
	// ---- 委托质押 ----
	CommissionBps             int64 `json:"commission_bps"`                        // 当前佣金（基点，默认 1000=10%）
	PendingCommissionBps      int64 `json:"pending_commission_bps,omitempty"`      // 待生效佣金
	CommissionEffectiveHeight int64 `json:"commission_effective_height,omitempty"` // 待生效佣金生效高度
	RewardUMK                 int64 `json:"reward_umk,omitempty"`                  // 验证者可领取收益（佣金+自质押份额）
}

// Delegation 一名委托人对某验证者的委托。AmountUMK 为生效委托额（计入权重、
// 参与收益分配与罚没共担）；RewardUMK 为可领取收益（claim 领取）。
type Delegation struct {
	AmountUMK       int64 `json:"amount_umk"`
	RewardUMK       int64 `json:"reward_umk,omitempty"`
	TotalSlashedUMK int64 `json:"total_slashed_umk,omitempty"`
	AutoCompound    bool  `json:"auto_compound,omitempty"` // 开启后收益达阈值自动转委托
}

// UnbondingDelegation 取消委托/验证者退出后进入解绑期的委托额，
// 期满回到委托人可用余额；解绑期内无收益、不计权重。
type UnbondingDelegation struct {
	Validator string `json:"validator"`
	AmountUMK int64  `json:"amount_umk"`
	EndHeight int64  `json:"end_height"`
}

// PendingValSet 已排期、延迟生效的验证者集快照
type PendingValSet struct {
	EffectiveHeight int64              `json:"effective_height"`
	Validators      []GenesisValidator `json:"validators"`
}

// State 链状态：余额、nonce、质押、验证者集排期、累计发行/销毁。
// 由创世 + 已确认区块重放得出，各节点确定性一致。
type State struct {
	ChainID           string                `json:"chain_id,omitempty"`
	Height            int64                 `json:"height"`
	LastHash          string                `json:"last_hash"`
	Balances          map[string]int64      `json:"balances_umk"`
	Nonces            map[string]int64      `json:"nonces"`
	Stakes            map[string]*StakeInfo `json:"stakes"`
	GenesisSet        []GenesisValidator    `json:"genesis_validators"`
	PendingSets       []PendingValSet       `json:"pending_valsets,omitempty"`
	UnbondingBlocks   int64                 `json:"unbonding_blocks"`
	ValSetDelayBlocks int64                 `json:"valset_delay_blocks"`
	TotalIssuedUMK    int64                 `json:"total_issued_umk"`
	TotalBurnedUMK    int64                 `json:"total_burned_umk"` // 含手续费销毁 + 罚没销毁
	// BaseFeeUMK 下一块（Height+1）适用的浮动基础费，自
	// types.FeeUpgradeHeight 块起生效；旧状态文件无此字段时为 0，
	// CurrentBaseFee() 按初始值 0.1 MK 处理。由已确认区块交易数
	// 确定性推导，重放/重启恢复一致。
	BaseFeeUMK int64 `json:"base_fee_umk,omitempty"`
	// ---- 罚没状态 ----
	SlashDoubleSignBps       int64             `json:"slash_double_sign_bps"`
	SlashReporterRewardBps   int64             `json:"slash_reporter_reward_bps"`
	DowntimeWindowBlocks     int64             `json:"downtime_window_blocks"`
	DowntimeMissThresholdBps int64             `json:"downtime_miss_threshold_bps"`
	JailBlocks               int64             `json:"jail_blocks"`
	TotalSlashedUMK          int64             `json:"total_slashed_umk,omitempty"` // 累计罚没总额（含举报奖励部分）
	SlashedEvidence          map[string]bool   `json:"slashed_evidence,omitempty"`  // "validator|height" 已罚登记，防重复罚
	Tombstoned               map[string]bool   `json:"tombstoned,omitempty"`        // 双签除名：永久不得再质押成为验证者
	VoteWindow               map[string][]bool `json:"vote_window,omitempty"`       // 每验证者最近窗口投票记录（true=已投票）
	DowntimeStarted          bool              `json:"downtime_started,omitempty"`  // 已见新版区块投票名单后，旧版 nil 名单不再接受
	// ---- 委托质押状态 ----
	MinDelegationUMK      int64                             `json:"min_delegation_umk"`
	DefaultCommissionBps  int64                             `json:"default_commission_bps"`
	MaxCommissionBps      int64                             `json:"max_commission_bps"`
	CommissionDelayBlocks int64                             `json:"commission_delay_blocks"`
	Delegations           map[string]map[string]*Delegation `json:"delegations,omitempty"`           // 验证者 -> 委托人 -> 委托
	UnbondingDelegations  map[string][]UnbondingDelegation  `json:"unbonding_delegations,omitempty"` // 委托人 -> 解绑中委托
	TotalDelegatedUMK     int64                             `json:"total_delegated_umk,omitempty"`   // 生效委托总额
	// ---- 转委托 ----
	RedelegateCooldownBlocks int64 `json:"redelegate_cooldown_blocks"`
	// RedelegationLocks 委托人 -> 验证者 -> 冷却结束高度：经转委托进入该
	// 验证者的委托，冷却期内不得再从该验证者转出（防刷/防逃罚，类 Cosmos）
	RedelegationLocks map[string]map[string]int64 `json:"redelegation_locks,omitempty"`
	// ---- 自动复投参数（创世定版）----
	AutoCompoundMinUMK      int64 `json:"auto_compound_min_umk"`
	AutoCompoundInterval    int64 `json:"auto_compound_interval_blocks"`
	AutoCompoundMaxPerBlock int64 `json:"auto_compound_max_per_block"`
	// blockIncome 本块累计手续费验证者分成（与出块奖励一起在块末分配），不落盘
	blockIncome int64
}

func GenesisState(g *Genesis) *State {
	s := &State{
		ChainID: g.ChainID,
		Height:  0, LastHash: "genesis",
		Balances: map[string]int64{}, Nonces: map[string]int64{},
		Stakes:                   map[string]*StakeInfo{},
		GenesisSet:               genesisSetWithWeight(g),
		UnbondingBlocks:          g.UnbondingPeriod(),
		ValSetDelayBlocks:        g.ValSetDelay(),
		SlashDoubleSignBps:       g.SlashDoubleSignRate(),
		SlashReporterRewardBps:   g.SlashReporterRewardRate(),
		DowntimeWindowBlocks:     g.DowntimeWindow(),
		DowntimeMissThresholdBps: g.DowntimeMissThreshold(),
		JailBlocks:               g.JailPeriod(),
		SlashedEvidence:          map[string]bool{},
		Tombstoned:               map[string]bool{},
		VoteWindow:               map[string][]bool{},
		MinDelegationUMK:         g.MinDelegation(),
		DefaultCommissionBps:     g.DefaultCommission(),
		MaxCommissionBps:         g.MaxCommission(),
		CommissionDelayBlocks:    g.CommissionDelay(),
		Delegations:              map[string]map[string]*Delegation{},
		UnbondingDelegations:     map[string][]UnbondingDelegation{},
		RedelegateCooldownBlocks: g.RedelegateCooldown(),
		RedelegationLocks:        map[string]map[string]int64{},
		AutoCompoundMinUMK:       g.AutoCompoundMin(),
		AutoCompoundInterval:     g.AutoCompoundInterval(),
		AutoCompoundMaxPerBlock:  g.AutoCompoundMax(),
	}
	for addr, amt := range g.Allocations {
		s.Balances[addr] += amt
		s.TotalIssuedUMK += amt
	}
	// 创世验证者质押为创世锁定的币，计入累计发行；退出解绑后回到其可用余额
	for _, v := range g.Validators {
		s.Stakes[v.Address] = &StakeInfo{AmountUMK: v.StakeUMK, PubKeyHex: v.PubKeyHex, MLDSAPubHex: v.MLDSAPubHex, Name: v.Name, CommissionBps: s.DefaultCommissionBps}
		s.TotalIssuedUMK += v.StakeUMK
	}
	return s
}

func (s *State) Clone() *State {
	c := *s
	c.Balances = make(map[string]int64, len(s.Balances))
	for k, v := range s.Balances {
		c.Balances[k] = v
	}
	c.Nonces = make(map[string]int64, len(s.Nonces))
	for k, v := range s.Nonces {
		c.Nonces[k] = v
	}
	c.Stakes = make(map[string]*StakeInfo, len(s.Stakes))
	for k, v := range s.Stakes {
		cp := *v
		c.Stakes[k] = &cp
	}
	c.SlashedEvidence = make(map[string]bool, len(s.SlashedEvidence))
	for k, v := range s.SlashedEvidence {
		c.SlashedEvidence[k] = v
	}
	c.Tombstoned = make(map[string]bool, len(s.Tombstoned))
	for k, v := range s.Tombstoned {
		c.Tombstoned[k] = v
	}
	c.VoteWindow = make(map[string][]bool, len(s.VoteWindow))
	for k, v := range s.VoteWindow {
		c.VoteWindow[k] = append([]bool{}, v...)
	}
	c.Delegations = make(map[string]map[string]*Delegation, len(s.Delegations))
	for val, m := range s.Delegations {
		cm := make(map[string]*Delegation, len(m))
		for d, del := range m {
			cp := *del
			cm[d] = &cp
		}
		c.Delegations[val] = cm
	}
	c.UnbondingDelegations = make(map[string][]UnbondingDelegation, len(s.UnbondingDelegations))
	for d, list := range s.UnbondingDelegations {
		c.UnbondingDelegations[d] = append([]UnbondingDelegation{}, list...)
	}
	c.RedelegationLocks = make(map[string]map[string]int64, len(s.RedelegationLocks))
	for d, m := range s.RedelegationLocks {
		cm := make(map[string]int64, len(m))
		for v, end := range m {
			cm[v] = end
		}
		c.RedelegationLocks[d] = cm
	}
	c.GenesisSet = append([]GenesisValidator{}, s.GenesisSet...)
	c.PendingSets = make([]PendingValSet, len(s.PendingSets))
	for i, p := range s.PendingSets {
		c.PendingSets[i] = PendingValSet{
			EffectiveHeight: p.EffectiveHeight,
			Validators:      append([]GenesisValidator{}, p.Validators...),
		}
	}
	return &c
}

// ValidatorSetFor 返回某高度生效的验证者集：取生效高度 <= height 的最新排期快照，
// 无排期时为创世集。质押/退出在区块 h 确认后，排期于 h+ValSetDelayBlocks 生效。
func (s *State) ValidatorSetFor(height int64) []GenesisValidator {
	set := s.GenesisSet
	for _, p := range s.PendingSets {
		if p.EffectiveHeight <= height {
			set = p.Validators
		}
	}
	return set
}

// DelegatedTotal 某验证者的生效委托总额
func (s *State) DelegatedTotal(validator string) int64 {
	var total int64
	for _, del := range s.Delegations[validator] {
		total += del.AmountUMK
	}
	return total
}

// DelegatorCount 某验证者委托人数（委托额 > 0）
func (s *State) DelegatorCount(validator string) int {
	n := 0
	for _, del := range s.Delegations[validator] {
		if del.AmountUMK > 0 {
			n++
		}
	}
	return n
}

// TotalWeight 验证者总权重 = 自质押 + 委托总额（活跃集排序依据）
func (s *State) TotalWeight(validator string) int64 {
	var self int64
	if st, ok := s.Stakes[validator]; ok {
		self = st.AmountUMK
	}
	return self + s.DelegatedTotal(validator)
}

func genesisSetWithWeight(g *Genesis) []GenesisValidator {
	set := g.SortedValidators()
	for i := range set {
		set[i].TotalWeightUMK = set[i].StakeUMK
	}
	return set
}

// CandidateSet 由当前质押状态计算候选活跃集：未解绑、未监禁、未除名、
// 自质押 >= 12000 MK（防空壳验证者：只有委托、没有自质押不能进集），
// 按总权重（自质押+委托）降序（同权重按地址升序）取前 14；
// 返回集按地址排序（轮转用）。
func (s *State) CandidateSet() []GenesisValidator {
	type cand struct {
		addr   string
		st     *StakeInfo
		weight int64
	}
	var cands []cand
	for addr, st := range s.Stakes {
		if st.Unbonding || st.Jailed || s.Tombstoned[addr] || st.AmountUMK < types.ValidatorMinStakeUMK {
			continue
		}
		cands = append(cands, cand{addr, st, s.TotalWeight(addr)})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].weight != cands[j].weight {
			return cands[i].weight > cands[j].weight
		}
		return cands[i].addr < cands[j].addr
	})
	if len(cands) > types.MaxValidators {
		cands = cands[:types.MaxValidators]
	}
	set := make([]GenesisValidator, 0, len(cands))
	for _, c := range cands {
		set = append(set, GenesisValidator{
			Name: c.st.Name, Address: c.addr, PubKeyHex: c.st.PubKeyHex, MLDSAPubHex: c.st.MLDSAPubHex,
			StakeUMK: c.st.AmountUMK, TotalWeightUMK: c.weight,
		})
	}
	sort.Slice(set, func(i, j int) bool { return set[i].Address < set[j].Address })
	return set
}

func sameValSet(a, b []GenesisValidator) bool {
	if len(a) != len(b) {
		return false
	}
	// 两集均按地址排序
	for i := range a {
		if a[i].Address != b[i].Address || a[i].StakeUMK != b[i].StakeUMK || a[i].TotalWeightUMK != b[i].TotalWeightUMK || a[i].PubKeyHex != b[i].PubKeyHex || a[i].MLDSAPubHex != b[i].MLDSAPubHex {
			return false
		}
	}
	return true
}

// scheduleValSet 在区块 blockHeight 应用后，把候选集排期到 blockHeight+delay 生效。
// 候选为空时不排期（保留上一集，避免链因无人出块永久停摆；最后一名验证者
// 退出后仍保留在集内直至有新验证者加入，其质押币照常解绑返还）。
func (s *State) scheduleValSet(blockHeight int64) {
	candidate := s.CandidateSet()
	if len(candidate) == 0 {
		return
	}
	effective := blockHeight + s.ValSetDelayBlocks
	if effective <= blockHeight {
		effective = blockHeight + 1
	}
	if sameValSet(candidate, s.ValidatorSetFor(effective)) {
		return
	}
	// 同生效高度的旧排期被覆盖；更晚的排期保留（后续区块会再排期修正）
	out := s.PendingSets[:0]
	for _, p := range s.PendingSets {
		if p.EffectiveHeight != effective {
			out = append(out, p)
		}
	}
	s.PendingSets = append(out, PendingValSet{EffectiveHeight: effective, Validators: candidate})
	sort.Slice(s.PendingSets, func(i, j int) bool {
		return s.PendingSets[i].EffectiveHeight < s.PendingSets[j].EffectiveHeight
	})
	// 修剪：只保留最近一个已生效快照 + 全部未生效排期
	keepFrom := 0
	for i, p := range s.PendingSets {
		if p.EffectiveHeight <= blockHeight {
			keepFrom = i
		}
	}
	s.PendingSets = append([]PendingValSet{}, s.PendingSets[keepFrom:]...)
}

// CurrentBaseFee 下一块适用的基础费（旧状态无字段/低于下限时取下限=初始值）
func (s *State) CurrentBaseFee() int64 {
	if s.BaseFeeUMK < types.BaseFeeFloorUMK {
		return types.BaseFeeFloorUMK
	}
	return s.BaseFeeUMK
}

// RequiredMinFee 指定高度区块内交易的最低手续费：激活高度前为旧
// 最低费 0.01 MK，激活后为当块基础费。双签证据交易免手续费
// （fee 可为 0；若付费须 >= 此值），不在此函数处理。
func (s *State) RequiredMinFee(blockHeight int64) int64 {
	if blockHeight >= types.FeeUpgradeHeight {
		return s.CurrentBaseFee()
	}
	return types.MinFeeUMK
}

// CheckTxAgainst 检查一笔交易对当前状态是否可执行（余额/nonce/质押状态）
func (s *State) CheckTxAgainst(tx *Tx) error {
	if EffectiveChainID(tx.ChainID) != EffectiveChainID(s.ChainID) {
		return fmt.Errorf("tx chain_id %q does not match this chain %q (cross-chain replay rejected)", EffectiveChainID(tx.ChainID), EffectiveChainID(s.ChainID))
	}
	if err := tx.VerifyBasic(); err != nil {
		return err
	}
	// 手续费下限按下一块高度判定：激活前 0.01 MK，激活后为基础费。
	// 证据交易免手续费（fee=0 合法），付费则须达下限。
	if minFee := s.RequiredMinFee(s.Height + 1); tx.FeeUMK < minFee && !(tx.Kind() == TxEvidence && tx.FeeUMK == 0) {
		return fmt.Errorf("fee %d umk below required minimum %d umk for height %d", tx.FeeUMK, minFee, s.Height+1)
	}
	if tx.Nonce != s.Nonces[tx.From] {
		return fmt.Errorf("bad nonce: tx %d, account %d", tx.Nonce, s.Nonces[tx.From])
	}
	switch tx.Kind() {
	case TxTransfer:
		if s.Balances[tx.From] < tx.AmountUMK+tx.FeeUMK {
			return errors.New("insufficient balance")
		}
	case TxStake:
		if s.Tombstoned[tx.From] {
			return errors.New("validator tombstoned for double-signing, cannot stake again")
		}
		if st, ok := s.Stakes[tx.From]; ok && st.Unbonding {
			return errors.New("account is unbonding, cannot stake until unbonding completes")
		}
		if s.Balances[tx.From] < tx.AmountUMK+tx.FeeUMK {
			return errors.New("insufficient balance for stake + fee")
		}
	case TxUnstake:
		st, ok := s.Stakes[tx.From]
		if !ok || st.AmountUMK <= 0 {
			return errors.New("no stake to unstake")
		}
		if st.Unbonding {
			return errors.New("already unbonding")
		}
		if s.Balances[tx.From]+st.RewardUMK < tx.FeeUMK {
			return errors.New("insufficient balance for fee")
		}
	case TxUnjail:
		st, ok := s.Stakes[tx.From]
		if !ok || !st.Jailed {
			return errors.New("validator is not jailed")
		}
		if s.Height+1 < st.JailEndHeight {
			return fmt.Errorf("jail not over until height %d", st.JailEndHeight)
		}
		if st.Unbonding {
			return errors.New("validator is unbonding, cannot unjail")
		}
		if s.Balances[tx.From]+st.RewardUMK < tx.FeeUMK {
			return errors.New("insufficient balance for fee")
		}
	case TxDelegate:
		if tx.AmountUMK < s.MinDelegationUMK {
			return fmt.Errorf("delegation below minimum %d umk (1 MK)", s.MinDelegationUMK)
		}
		st, ok := s.Stakes[tx.To]
		if !ok || st.AmountUMK < types.ValidatorMinStakeUMK {
			return errors.New("validator not found or self-stake below 12000 MK")
		}
		if st.Unbonding || s.Tombstoned[tx.To] {
			return errors.New("validator is unbonding/tombstoned, cannot delegate")
		}
		// 监禁中/候选验证者可委托（监禁期无收益，候选进集后才有收益）
		if s.Balances[tx.From] < tx.AmountUMK+tx.FeeUMK {
			return errors.New("insufficient balance for delegation + fee")
		}
	case TxUndelegate:
		del := s.Delegations[tx.To][tx.From]
		if del == nil || del.AmountUMK < tx.AmountUMK {
			return errors.New("insufficient delegated amount to undelegate")
		}
		if s.Balances[tx.From] < tx.FeeUMK {
			return errors.New("insufficient balance for fee")
		}
	case TxRedelegate:
		del := s.Delegations[tx.SrcValidator][tx.From]
		if del == nil || del.AmountUMK < tx.AmountUMK {
			return errors.New("insufficient delegated amount at source validator to redelegate")
		}
		// 最低额：转入额须 >= 最低委托 1 MK；全额转走可例外（清仓不留尘埃委托）
		if tx.AmountUMK < s.MinDelegationUMK && tx.AmountUMK != del.AmountUMK {
			return fmt.Errorf("redelegation below minimum %d umk (1 MK), unless moving the full delegation", s.MinDelegationUMK)
		}
		// 冷却期：经转委托进入源验证者的委托，冷却未满不得再转出
		if end := s.RedelegationLocks[tx.From][tx.SrcValidator]; end > s.Height+1 {
			return fmt.Errorf("redelegation cooldown: delegation at source validator locked until height %d", end)
		}
		st, ok := s.Stakes[tx.To]
		if !ok || st.AmountUMK < types.ValidatorMinStakeUMK {
			return errors.New("destination validator not found or self-stake below 12000 MK")
		}
		if st.Unbonding || s.Tombstoned[tx.To] {
			return errors.New("destination validator is unbonding/tombstoned, cannot redelegate")
		}
		if s.Balances[tx.From] < tx.FeeUMK {
			return errors.New("insufficient balance for fee")
		}
	case TxSetAutoCompound:
		del := s.Delegations[tx.To][tx.From]
		if del == nil || (del.AmountUMK <= 0 && del.RewardUMK <= 0) {
			return errors.New("no delegation at this validator to toggle auto-compound")
		}
		// 手续费可从该验证者处可领取收益扣（余额为 0 也能开关，避免死锁）
		if s.Balances[tx.From]+del.RewardUMK < tx.FeeUMK {
			return errors.New("insufficient balance + reward for fee")
		}
	case TxClaim:
		// 手续费可从领取的收益里扣（余额为 0 也能 claim，避免死锁）
		if s.ClaimableReward(tx.From, tx.To) <= 0 {
			return errors.New("no claimable reward")
		}
		if s.Balances[tx.From]+s.ClaimableReward(tx.From, tx.To) < tx.FeeUMK {
			return errors.New("insufficient balance + reward for fee")
		}
	case TxSetCommission:
		st, ok := s.Stakes[tx.From]
		if !ok {
			return errors.New("only a staked validator can set commission")
		}
		if tx.CommissionBps > s.MaxCommissionBps {
			return fmt.Errorf("commission above maximum %d bps (50%%)", s.MaxCommissionBps)
		}
		if s.Balances[tx.From]+st.RewardUMK < tx.FeeUMK {
			return errors.New("insufficient balance for fee")
		}
	case TxEvidence:
		ev := tx.Evidence
		if ev.Height > s.Height+1 {
			return errors.New("evidence height in the future")
		}
		if s.SlashedEvidence[ev.ID()] {
			return errors.New("evidence already slashed for this validator and height")
		}
		st, ok := s.Stakes[ev.Validator]
		if !ok || st.AmountUMK <= 0 {
			return errors.New("evidence validator has no stake to slash (too late or never staked)")
		}
		if st.PubKeyHex != ev.PubKeyHex || st.MLDSAPubHex != ev.MLDSAPubKeyHex {
			return errors.New("evidence pubkeys do not match validator stake entry")
		}
		if s.Balances[tx.From] < tx.FeeUMK {
			return errors.New("insufficient balance for fee")
		}
	}
	return nil
}

// applyTx 在状态上执行一笔已校验的交易。手续费分账：激活高度前
// 90% 给提议者、10% 销毁；激活后基础费全额销毁、超出部分（小费）
// 给提议者。
// blockHeight 用于计算解绑结束高度。
func (s *State) applyTx(tx *Tx, proposer string, blockHeight int64) error {
	if err := s.CheckTxAgainst(tx); err != nil {
		return err
	}
	// evidence 交易免手续费（fee 可为 0）；其余按高度分账
	var valFee, burn int64
	if tx.FeeUMK > 0 {
		var err error
		if blockHeight >= types.FeeUpgradeHeight {
			valFee, burn, err = keeper.SplitFeeDynamic(tx.FeeUMK, s.CurrentBaseFee())
		} else {
			valFee, burn, err = keeper.SplitFee(tx.FeeUMK)
		}
		if err != nil {
			return err
		}
	}
	switch tx.Kind() {
	case TxTransfer:
		s.Balances[tx.From] -= tx.AmountUMK + tx.FeeUMK
		s.Balances[tx.To] += tx.AmountUMK
	case TxStake:
		s.Balances[tx.From] -= tx.AmountUMK + tx.FeeUMK
		st, ok := s.Stakes[tx.From]
		if !ok {
			st = &StakeInfo{PubKeyHex: tx.PubKeyHex, MLDSAPubHex: tx.MLDSAPubKeyHex, CommissionBps: s.DefaultCommissionBps}
			s.Stakes[tx.From] = st
		}
		st.AmountUMK += tx.AmountUMK
		st.PubKeyHex = tx.PubKeyHex
		st.MLDSAPubHex = tx.MLDSAPubKeyHex
		if tx.Name != "" {
			st.Name = tx.Name
		}
	case TxUnstake:
		st := s.Stakes[tx.From]
		// 退出时未领取的验证者收益自动入账（手续费从中扣）
		s.Balances[tx.From] += st.RewardUMK - tx.FeeUMK
		st.RewardUMK = 0
		st.Unbonding = true
		st.UnbondEndHeight = blockHeight + s.UnbondingBlocks
		st.Jailed = false
		st.JailEndHeight = 0
		delete(s.VoteWindow, tx.From)
		// 验证者退出：全部委托自动进入解绑期（与验证者同一结束高度），
		// 已累积的可领取收益保留，委托人可随时 claim
		s.moveDelegationsToUnbonding(tx.From, st.UnbondEndHeight)
	case TxUnjail:
		st := s.Stakes[tx.From]
		s.payFee(tx.From, tx.FeeUMK)
		st.Jailed = false
		st.JailEndHeight = 0
		// 清空离线窗口，回归后重新统计，避免刚回来就因旧记录再被监禁
		delete(s.VoteWindow, tx.From)
	case TxDelegate:
		s.Balances[tx.From] -= tx.AmountUMK + tx.FeeUMK
		if s.Delegations == nil {
			s.Delegations = map[string]map[string]*Delegation{}
		}
		m := s.Delegations[tx.To]
		if m == nil {
			m = map[string]*Delegation{}
			s.Delegations[tx.To] = m
		}
		del := m[tx.From]
		if del == nil {
			del = &Delegation{}
			m[tx.From] = del
		}
		del.AmountUMK += tx.AmountUMK
		s.TotalDelegatedUMK += tx.AmountUMK
	case TxUndelegate:
		s.Balances[tx.From] -= tx.FeeUMK
		del := s.Delegations[tx.To][tx.From]
		del.AmountUMK -= tx.AmountUMK
		s.TotalDelegatedUMK -= tx.AmountUMK
		s.addUnbondingDelegation(tx.From, tx.To, tx.AmountUMK, blockHeight+s.UnbondingBlocks)
	case TxRedelegate:
		s.Balances[tx.From] -= tx.FeeUMK
		src := s.Delegations[tx.SrcValidator][tx.From]
		src.AmountUMK -= tx.AmountUMK // 源处已累积可领取收益保留，随时 claim
		if s.Delegations == nil {
			s.Delegations = map[string]map[string]*Delegation{}
		}
		m := s.Delegations[tx.To]
		if m == nil {
			m = map[string]*Delegation{}
			s.Delegations[tx.To] = m
		}
		dst := m[tx.From]
		if dst == nil {
			dst = &Delegation{}
			m[tx.From] = dst
		}
		dst.AmountUMK += tx.AmountUMK // 生效委托总额不变，只是权重在验证者间转移
		if s.RedelegationLocks == nil {
			s.RedelegationLocks = map[string]map[string]int64{}
		}
		locks := s.RedelegationLocks[tx.From]
		if locks == nil {
			locks = map[string]int64{}
			s.RedelegationLocks[tx.From] = locks
		}
		locks[tx.To] = blockHeight + s.RedelegateCooldownBlocks
	case TxSetAutoCompound:
		del := s.Delegations[tx.To][tx.From]
		// 手续费先扣余额，不足扣该处可领取收益
		if s.Balances[tx.From] >= tx.FeeUMK {
			s.Balances[tx.From] -= tx.FeeUMK
		} else {
			del.RewardUMK -= tx.FeeUMK - s.Balances[tx.From]
			s.Balances[tx.From] = 0
		}
		del.AutoCompound = tx.AutoCompound
	case TxClaim:
		s.Balances[tx.From] += s.claimRewards(tx.From, tx.To) - tx.FeeUMK
	case TxSetCommission:
		st := s.Stakes[tx.From]
		s.payFee(tx.From, tx.FeeUMK)
		// 佣金变更延迟生效，防钓鱼式突然涨佣金；再次调整覆盖待生效值并重新计时
		st.PendingCommissionBps = tx.CommissionBps
		st.CommissionEffectiveHeight = blockHeight + s.CommissionDelayBlocks
		if s.CommissionDelayBlocks <= 0 {
			st.CommissionEffectiveHeight = blockHeight + 1
		}
	case TxEvidence:
		s.Balances[tx.From] -= tx.FeeUMK
		ev := tx.Evidence
		st := s.Stakes[ev.Validator]
		// 罚没共担：自质押与每名委托人的委托额各罚 5%（向下取整到 umk）
		selfSlash := mulDivFloor(st.AmountUMK, s.SlashDoubleSignBps, 10000)
		type delSlash struct {
			addr  string
			slash int64
		}
		var delSlashes []delSlash
		slash := selfSlash
		for addr, del := range s.Delegations[ev.Validator] {
			ds := mulDivFloor(del.AmountUMK, s.SlashDoubleSignBps, 10000)
			if ds > 0 {
				delSlashes = append(delSlashes, delSlash{addr, ds})
				slash += ds
			}
		}
		if slash <= 0 {
			return errors.New("slash amount is zero")
		}
		reward := mulDivFloor(slash, s.SlashReporterRewardBps, 10000)
		st.AmountUMK -= selfSlash
		for _, ds := range delSlashes {
			del := s.Delegations[ev.Validator][ds.addr]
			del.AmountUMK -= ds.slash
			del.TotalSlashedUMK += ds.slash
			s.TotalDelegatedUMK -= ds.slash
		}
		st.TotalSlashedUMK += slash
		s.TotalSlashedUMK += slash
		s.Balances[tx.From] += reward      // 举报奖励 10%（自己举报自己也照常）
		s.TotalBurnedUMK += slash - reward // 其余 90% 销毁
		s.SlashedEvidence[ev.ID()] = true
		s.Tombstoned[ev.Validator] = true // 除名：永久不得再成为验证者
		// 立即排除出候选集；活跃集按现有延迟机制在 blockHeight+delay 生效移除。
		// 剩余质押与全部委托进入解绑期（已在解绑则保留原结束高度）。
		if !st.Unbonding {
			st.Unbonding = true
			st.UnbondEndHeight = blockHeight + s.UnbondingBlocks
		}
		st.Jailed = false
		st.JailEndHeight = 0
		delete(s.VoteWindow, ev.Validator)
		s.moveDelegationsToUnbonding(ev.Validator, st.UnbondEndHeight)
	}
	// 手续费验证者分成先记入本块收入，块末与出块奖励一起按委托比例分配
	s.blockIncome += valFee
	s.TotalBurnedUMK += burn
	s.Nonces[tx.From]++
	return nil
}

// accountDowntime 按区块记录的上一高度投票名单做离线记账与监禁判定。
// 确定性：名单写在已确认区块里（提议者记录、含迟到投票），所有节点
// 基于同一份名单得出一致结论，不靠本地时钟或本地观察。
// 规则：验证者在最近 DowntimeWindowBlocks 个其所在集的区块中，
// 错过投票比例 > 阈值（默认窗口 1000 块、>50%）则监禁 JailBlocks 块
// （默认 1 天），不罚没——离线多为运维故障，罚没留给双签等作恶。
// 窗口未填满不判定（新验证者有观察期）。监禁期满需 unjail 自签回归。
func (s *State) accountDowntime(b *Block) error {
	if b.Height <= 1 {
		return nil
	}
	if b.PrevVoters == nil {
		if s.DowntimeStarted {
			return errors.New("block missing prev_voters (downtime accounting requires it)")
		}
		return nil // 旧版区块兼容：跳过记账
	}
	s.DowntimeStarted = true
	prevSet := s.ValidatorSetFor(b.Height - 1)
	voted := make(map[string]bool, len(b.PrevVoters))
	for _, addr := range b.PrevVoters {
		if !SetContains(prevSet, addr) {
			return fmt.Errorf("prev_voter %s not in validator set for height %d", addr, b.Height-1)
		}
		voted[addr] = true
	}
	if s.VoteWindow == nil {
		s.VoteWindow = map[string][]bool{}
	}
	for _, v := range prevSet {
		signed := voted[v.Address]
		win := append(s.VoteWindow[v.Address], signed)
		if int64(len(win)) > s.DowntimeWindowBlocks {
			win = win[int64(len(win))-s.DowntimeWindowBlocks:]
		}
		s.VoteWindow[v.Address] = win
		st, ok := s.Stakes[v.Address]
		if !ok {
			continue
		}
		if signed {
			st.SignedBlocks++
		} else {
			st.MissedBlocks++
		}
		if st.Unbonding || st.Jailed || s.Tombstoned[v.Address] {
			continue
		}
		if int64(len(win)) < s.DowntimeWindowBlocks {
			continue // 窗口未满，观察期
		}
		missed := int64(0)
		for _, ok := range win {
			if !ok {
				missed++
			}
		}
		if missed*10000 > s.DowntimeWindowBlocks*s.DowntimeMissThresholdBps {
			st.Jailed = true
			st.JailEndHeight = b.Height + s.JailBlocks
			delete(s.VoteWindow, v.Address) // 回归后重新统计
		}
	}
	return nil
}

// matureUnbonding 把到达解绑结束高度的质押/委托币返还可用余额。
// 验证者质押到期时，其未领取的验证者收益一并自动入账（避免随条目删除丢失）。
func (s *State) matureUnbonding(height int64) {
	for addr, st := range s.Stakes {
		if st.Unbonding && st.UnbondEndHeight <= height {
			s.Balances[addr] += st.AmountUMK + st.RewardUMK
			delete(s.Stakes, addr)
		}
	}
	for delegator, locks := range s.RedelegationLocks {
		for val, end := range locks {
			if end <= height {
				delete(locks, val)
			}
		}
		if len(locks) == 0 {
			delete(s.RedelegationLocks, delegator)
		}
	}
	for delegator, list := range s.UnbondingDelegations {
		keep := list[:0]
		for _, e := range list {
			if e.EndHeight <= height {
				s.Balances[delegator] += e.AmountUMK
			} else {
				keep = append(keep, e)
			}
		}
		if len(keep) == 0 {
			delete(s.UnbondingDelegations, delegator)
		} else {
			s.UnbondingDelegations[delegator] = keep
		}
	}
}

// ValidateAndApplyBlock 校验并应用一个已确认区块到状态（调用方先 Clone 做试算时用副本）
func (s *State) ValidateAndApplyBlock(b *Block) error {
	if b.Height != s.Height+1 {
		return fmt.Errorf("height gap: block %d, tip %d", b.Height, s.Height)
	}
	if b.PrevHash != s.LastHash {
		return errors.New("prev hash mismatch")
	}
	set := s.ValidatorSetFor(b.Height)
	if err := ValidateBlockStructure(s.ChainID, set, b); err != nil {
		return err
	}
	// 先在副本上试算全部交易，全部成功才落到真状态
	trial := s.Clone()
	trial.blockIncome = 0
	trial.applyPendingCommissions(b.Height)
	trial.matureUnbonding(b.Height)
	for _, tx := range b.Txs {
		if err := trial.applyTx(tx, b.Proposer, b.Height); err != nil {
			return fmt.Errorf("tx %s: %w", tx.ID()[:8], err)
		}
	}
	if err := trial.accountDowntime(b); err != nil {
		return err
	}
	// 提议者本块总收入 = 出块奖励 + 手续费分成（激活前 90%、激活后小费），按委托比例分配
	trial.distributeProposerIncome(b.Proposer, b.RewardUMK+trial.blockIncome)
	trial.blockIncome = 0
	trial.settleAutoCompound(b.Height)
	// 浮动基础费：激活块起按本块交易数推导下一块基础费（确定性）。
	// 激活前保持 0（旧状态兼容），CurrentBaseFee() 读作初始值。
	if b.Height >= types.FeeUpgradeHeight {
		trial.BaseFeeUMK = keeper.NextBaseFee(trial.CurrentBaseFee(), len(b.Txs))
	}
	trial.TotalIssuedUMK += b.RewardUMK
	trial.Height = b.Height
	trial.LastHash = b.Hash
	trial.scheduleValSet(b.Height)
	*s = *trial
	return nil
}

// ---------- 委托质押 ----------

// payFee 付手续费：先扣可用余额，不足部分扣验证者可领取收益
// （创世验证者余额为 0、收益可领取，避免付不起退出/佣金手续费的死锁）
func (s *State) payFee(addr string, fee int64) {
	if s.Balances[addr] >= fee {
		s.Balances[addr] -= fee
		return
	}
	rest := fee - s.Balances[addr]
	s.Balances[addr] = 0
	if st, ok := s.Stakes[addr]; ok {
		st.RewardUMK -= rest
	}
}

// mulDivFloor 计算 a*b/c 向下取整（big.Int 防溢出：委托额可达预挖量级）
func mulDivFloor(a, b, c int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	r := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	r.Quo(r, big.NewInt(c))
	return r.Int64()
}

func (s *State) addUnbondingDelegation(delegator, validator string, amount, endHeight int64) {
	if amount <= 0 {
		return
	}
	if s.UnbondingDelegations == nil {
		s.UnbondingDelegations = map[string][]UnbondingDelegation{}
	}
	s.UnbondingDelegations[delegator] = append(s.UnbondingDelegations[delegator],
		UnbondingDelegation{Validator: validator, AmountUMK: amount, EndHeight: endHeight})
}

// moveDelegationsToUnbonding 验证者退出/除名时，全部生效委托转入解绑期。
// 已累积可领取收益保留在 Delegation 中，委托人可随时 claim。
func (s *State) moveDelegationsToUnbonding(validator string, endHeight int64) {
	for delegator, del := range s.Delegations[validator] {
		if del.AmountUMK > 0 {
			s.addUnbondingDelegation(delegator, validator, del.AmountUMK, endHeight)
			s.TotalDelegatedUMK -= del.AmountUMK
			del.AmountUMK = 0
		}
	}
}

// ClaimableReward 某账户可领取收益：validator 为空 = 自有验证者收益 + 全部委托收益；
// 指定 validator = 该验证者处的委托收益（validator==account 时含自有收益）
func (s *State) ClaimableReward(account, validator string) int64 {
	var total int64
	if validator == "" {
		if st, ok := s.Stakes[account]; ok {
			total += st.RewardUMK
		}
		for _, m := range s.Delegations {
			if del := m[account]; del != nil {
				total += del.RewardUMK
			}
		}
		return total
	}
	if validator == account {
		if st, ok := s.Stakes[account]; ok {
			total += st.RewardUMK
		}
	}
	if del := s.Delegations[validator][account]; del != nil {
		total += del.RewardUMK
	}
	return total
}

// claimRewards 把可领取收益清零并返回总额（调用方入账）
func (s *State) claimRewards(account, validator string) int64 {
	var total int64
	if validator == "" || validator == account {
		if st, ok := s.Stakes[account]; ok {
			total += st.RewardUMK
			st.RewardUMK = 0
		}
	}
	if validator == "" {
		for _, m := range s.Delegations {
			if del := m[account]; del != nil {
				total += del.RewardUMK
				del.RewardUMK = 0
			}
		}
	} else if del := s.Delegations[validator][account]; del != nil {
		total += del.RewardUMK
		del.RewardUMK = 0
	}
	return total
}

// applyPendingCommissions 到达生效高度的佣金变更落到当前佣金
func (s *State) applyPendingCommissions(height int64) {
	for _, st := range s.Stakes {
		if st.CommissionEffectiveHeight > 0 && st.CommissionEffectiveHeight <= height {
			st.CommissionBps = st.PendingCommissionBps
			st.PendingCommissionBps = 0
			st.CommissionEffectiveHeight = 0
		}
	}
}

// settleAutoCompound 自动复投结算：每 AutoCompoundInterval 块执行一次，
// 开启复投且可领取收益 >= 阈值的委托，收益全额转为对同一验证者的新增委托。
// 确定性：按验证者地址、委托人地址排序扫描，每块最多结算 MaxPerBlock 笔，
// 超出部分顺延到下一结算块——所有节点结果一致。
// 交互规则：
//   - 验证者已退出解绑/被除名：跳过（收益保留可 claim，不复活已退出委托）
//   - 委托额已为 0（全额取消委托）：跳过，不自动重建委托
//   - 监禁中的验证者：照常复投（仍是绑定状态，只是监禁期无新收益）
//   - 罚没：复投新增委托与原委托同比例共担；未复投收益保留可 claim
//   - 转委托冷却：复投不新建/不延长冷却锁；已有冷却锁期间复投的金额
//     与原委托一起受该锁约束（冷却期内不得转委托转出，取消委托不受限）
func (s *State) settleAutoCompound(height int64) {
	if s.AutoCompoundInterval <= 0 || height%s.AutoCompoundInterval != 0 {
		return
	}
	validators := make([]string, 0, len(s.Delegations))
	for val := range s.Delegations {
		validators = append(validators, val)
	}
	sort.Strings(validators)
	settled := int64(0)
	for _, val := range validators {
		if settled >= s.AutoCompoundMaxPerBlock {
			return
		}
		st, ok := s.Stakes[val]
		if !ok || st.Unbonding || s.Tombstoned[val] {
			continue
		}
		delegators := make([]string, 0, len(s.Delegations[val]))
		for addr := range s.Delegations[val] {
			delegators = append(delegators, addr)
		}
		sort.Strings(delegators)
		for _, addr := range delegators {
			if settled >= s.AutoCompoundMaxPerBlock {
				return
			}
			del := s.Delegations[val][addr]
			if !del.AutoCompound || del.AmountUMK <= 0 || del.RewardUMK < s.AutoCompoundMinUMK {
				continue
			}
			del.AmountUMK += del.RewardUMK
			s.TotalDelegatedUMK += del.RewardUMK
			del.RewardUMK = 0
			settled++
		}
	}
}

// distributeProposerIncome 分配提议者本块总收入（出块奖励+手续费90%）：
// 先扣佣金（默认10%）归验证者，剩余按 自质押:各委托额 比例分配；
// 全部记为可领取收益（claim 领取）。精确到 umk、向下取整，
// 舍入余数归验证者。无委托时全部归验证者（佣金与份额合并）。
func (s *State) distributeProposerIncome(proposer string, income int64) {
	if income <= 0 {
		return
	}
	st, ok := s.Stakes[proposer]
	if !ok {
		s.Balances[proposer] += income // 提议者质押条目已不存在时兜底直入余额
		return
	}
	commission := mulDivFloor(income, st.CommissionBps, 10000)
	rest := income - commission
	totalWeight := s.TotalWeight(proposer)
	var distributed int64
	if totalWeight > 0 && rest > 0 {
		selfShare := mulDivFloor(rest, st.AmountUMK, totalWeight)
		st.RewardUMK += selfShare
		distributed += selfShare
		// 委托人按地址排序遍历，保证确定性
		delegators := make([]string, 0, len(s.Delegations[proposer]))
		for addr := range s.Delegations[proposer] {
			delegators = append(delegators, addr)
		}
		sort.Strings(delegators)
		for _, addr := range delegators {
			del := s.Delegations[proposer][addr]
			if del.AmountUMK <= 0 {
				continue
			}
			share := mulDivFloor(rest, del.AmountUMK, totalWeight)
			del.RewardUMK += share
			distributed += share
		}
	}
	// 佣金 + 舍入余数归验证者
	st.RewardUMK += commission + (rest - distributed)
}

// ---------- 持久化：blocks.jsonl（已确认区块+投票）+ state.json 快照 ----------

func blocksPath(dataDir string) string { return filepath.Join(dataDir, "blocks.jsonl") }
func statePath(dataDir string) string  { return filepath.Join(dataDir, "state.json") }

// LoadChain 从数据目录重放已确认区块恢复状态。无数据则返回创世状态。
// 逐行兼容旧格式与 v2 紧凑格式（见 storage.go）。修剪过的区块跳过
// 投票 quorum 与提议者签名校验（签名已剥离），但哈希链、提议者轮转、
// 奖励、prev_voters、交易签名与状态转移仍逐块校验；修剪段的完整性
// 由其后未修剪区块的 prev_hash 链与全网 tip 哈希锚定——本地文件被
// 篡改重算哈希链会导致 tip 与对端不一致而无法继续共识，不会静默分叉。
func LoadChain(g *Genesis, dataDir string) (*State, []*CommittedBlock, error) {
	state := GenesisState(g)
	var blocks []*CommittedBlock
	f, err := os.Open(blocksPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return state, blocks, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		cb, err := decodeStoredLine(line, state.ValidatorSetFor)
		if err != nil {
			return nil, nil, fmt.Errorf("corrupt blocks.jsonl: %w", err)
		}
		if !cb.Block.Pruned {
			if err := ValidateVotes(state.ChainID, state.ValidatorSetFor(cb.Block.Height), cb.Block, cb.Votes); err != nil {
				return nil, nil, fmt.Errorf("stored block %d votes invalid: %w", cb.Block.Height, err)
			}
		}
		if err := state.ValidateAndApplyBlock(cb.Block); err != nil {
			return nil, nil, fmt.Errorf("stored block %d invalid: %w", cb.Block.Height, err)
		}
		blocks = append(blocks, cb)
	}
	return state, blocks, sc.Err()
}

// AppendBlock 以 v2 紧凑格式追加已确认区块到 blocks.jsonl 并刷新 state.json 快照
func AppendBlock(dataDir string, cb *CommittedBlock, state *State) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(blocksPath(dataDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	b, err := encodeStoredBlock(cb)
	if err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()
	sb, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(dataDir), append(sb, '\n'), 0o644)
}
