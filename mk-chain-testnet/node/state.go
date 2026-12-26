package node

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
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
}

// PendingValSet 已排期、延迟生效的验证者集快照
type PendingValSet struct {
	EffectiveHeight int64              `json:"effective_height"`
	Validators      []GenesisValidator `json:"validators"`
}

// State 链状态：余额、nonce、质押、验证者集排期、累计发行/销毁。
// 由创世 + 已确认区块重放得出，各节点确定性一致。
type State struct {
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
}

func GenesisState(g *Genesis) *State {
	s := &State{
		Height: 0, LastHash: "genesis",
		Balances: map[string]int64{}, Nonces: map[string]int64{},
		Stakes:                   map[string]*StakeInfo{},
		GenesisSet:               g.SortedValidators(),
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
	}
	for addr, amt := range g.Allocations {
		s.Balances[addr] += amt
		s.TotalIssuedUMK += amt
	}
	// 创世验证者质押为创世锁定的币，计入累计发行；退出解绑后回到其可用余额
	for _, v := range g.Validators {
		s.Stakes[v.Address] = &StakeInfo{AmountUMK: v.StakeUMK, PubKeyHex: v.PubKeyHex, MLDSAPubHex: v.MLDSAPubHex, Name: v.Name}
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

// CandidateSet 由当前质押状态计算候选活跃集：未解绑、未监禁、未除名、
// 质押 >= 12000 MK，按质押额降序（同额按地址升序）取前 105；
// 返回集按地址排序（轮转用）。
func (s *State) CandidateSet() []GenesisValidator {
	type cand struct {
		addr string
		st   *StakeInfo
	}
	var cands []cand
	for addr, st := range s.Stakes {
		if st.Unbonding || st.Jailed || s.Tombstoned[addr] || st.AmountUMK < types.ValidatorMinStakeUMK {
			continue
		}
		cands = append(cands, cand{addr, st})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].st.AmountUMK != cands[j].st.AmountUMK {
			return cands[i].st.AmountUMK > cands[j].st.AmountUMK
		}
		return cands[i].addr < cands[j].addr
	})
	if len(cands) > types.MaxValidators {
		cands = cands[:types.MaxValidators]
	}
	set := make([]GenesisValidator, 0, len(cands))
	for _, c := range cands {
		set = append(set, GenesisValidator{
			Name: c.st.Name, Address: c.addr, PubKeyHex: c.st.PubKeyHex, MLDSAPubHex: c.st.MLDSAPubHex, StakeUMK: c.st.AmountUMK,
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
		if a[i].Address != b[i].Address || a[i].StakeUMK != b[i].StakeUMK || a[i].PubKeyHex != b[i].PubKeyHex || a[i].MLDSAPubHex != b[i].MLDSAPubHex {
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

// CheckTxAgainst 检查一笔交易对当前状态是否可执行（余额/nonce/质押状态）
func (s *State) CheckTxAgainst(tx *Tx) error {
	if err := tx.VerifyBasic(); err != nil {
		return err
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
		if s.Balances[tx.From] < tx.FeeUMK {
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
		if s.Balances[tx.From] < tx.FeeUMK {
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

// applyTx 在状态上执行一笔已校验的交易，手续费 90% 给提议者、10% 销毁。
// blockHeight 用于计算解绑结束高度。
func (s *State) applyTx(tx *Tx, proposer string, blockHeight int64) error {
	if err := s.CheckTxAgainst(tx); err != nil {
		return err
	}
	// evidence 交易免手续费（fee 可为 0）；其余交易手续费 90/10 分账
	var valFee, burn int64
	if tx.FeeUMK > 0 {
		var err error
		valFee, burn, err = keeper.SplitFee(tx.FeeUMK)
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
			st = &StakeInfo{PubKeyHex: tx.PubKeyHex, MLDSAPubHex: tx.MLDSAPubKeyHex}
			s.Stakes[tx.From] = st
		}
		st.AmountUMK += tx.AmountUMK
		st.PubKeyHex = tx.PubKeyHex
		st.MLDSAPubHex = tx.MLDSAPubKeyHex
		if tx.Name != "" {
			st.Name = tx.Name
		}
	case TxUnstake:
		s.Balances[tx.From] -= tx.FeeUMK
		st := s.Stakes[tx.From]
		st.Unbonding = true
		st.UnbondEndHeight = blockHeight + s.UnbondingBlocks
		st.Jailed = false
		st.JailEndHeight = 0
		delete(s.VoteWindow, tx.From)
	case TxUnjail:
		s.Balances[tx.From] -= tx.FeeUMK
		st := s.Stakes[tx.From]
		st.Jailed = false
		st.JailEndHeight = 0
		// 清空离线窗口，回归后重新统计，避免刚回来就因旧记录再被监禁
		delete(s.VoteWindow, tx.From)
	case TxEvidence:
		s.Balances[tx.From] -= tx.FeeUMK
		ev := tx.Evidence
		st := s.Stakes[ev.Validator]
		slash := st.AmountUMK * s.SlashDoubleSignBps / 10000
		if slash <= 0 {
			return errors.New("slash amount is zero")
		}
		reward := slash * s.SlashReporterRewardBps / 10000
		st.AmountUMK -= slash
		st.TotalSlashedUMK += slash
		s.TotalSlashedUMK += slash
		s.Balances[tx.From] += reward      // 举报奖励 10%（自己举报自己也照常）
		s.TotalBurnedUMK += slash - reward // 其余 90% 销毁
		s.SlashedEvidence[ev.ID()] = true
		s.Tombstoned[ev.Validator] = true // 除名：永久不得再成为验证者
		// 立即排除出候选集；活跃集按现有延迟机制在 blockHeight+delay 生效移除。
		// 剩余质押进入解绑期（已在解绑则保留原结束高度）。
		if !st.Unbonding {
			st.Unbonding = true
			st.UnbondEndHeight = blockHeight + s.UnbondingBlocks
		}
		st.Jailed = false
		st.JailEndHeight = 0
		delete(s.VoteWindow, ev.Validator)
	}
	s.Balances[proposer] += valFee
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

// matureUnbonding 把到达解绑结束高度的质押币返还可用余额
func (s *State) matureUnbonding(height int64) {
	for addr, st := range s.Stakes {
		if st.Unbonding && st.UnbondEndHeight <= height {
			s.Balances[addr] += st.AmountUMK
			delete(s.Stakes, addr)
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
	if err := ValidateBlockStructure(set, b); err != nil {
		return err
	}
	// 先在副本上试算全部交易，全部成功才落到真状态
	trial := s.Clone()
	trial.matureUnbonding(b.Height)
	for _, tx := range b.Txs {
		if err := trial.applyTx(tx, b.Proposer, b.Height); err != nil {
			return fmt.Errorf("tx %s: %w", tx.ID()[:8], err)
		}
	}
	if err := trial.accountDowntime(b); err != nil {
		return err
	}
	trial.Balances[b.Proposer] += b.RewardUMK
	trial.TotalIssuedUMK += b.RewardUMK
	trial.Height = b.Height
	trial.LastHash = b.Hash
	trial.scheduleValSet(b.Height)
	*s = *trial
	return nil
}

// ---------- 持久化：blocks.jsonl（已确认区块+投票）+ state.json 快照 ----------

func blocksPath(dataDir string) string { return filepath.Join(dataDir, "blocks.jsonl") }
func statePath(dataDir string) string  { return filepath.Join(dataDir, "state.json") }

// LoadChain 从数据目录重放已确认区块恢复状态。无数据则返回创世状态。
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
		var cb CommittedBlock
		if err := json.Unmarshal(line, &cb); err != nil {
			return nil, nil, fmt.Errorf("corrupt blocks.jsonl: %w", err)
		}
		if err := ValidateVotes(state.ValidatorSetFor(cb.Block.Height), cb.Block, cb.Votes); err != nil {
			return nil, nil, fmt.Errorf("stored block %d votes invalid: %w", cb.Block.Height, err)
		}
		if err := state.ValidateAndApplyBlock(cb.Block); err != nil {
			return nil, nil, fmt.Errorf("stored block %d invalid: %w", cb.Block.Height, err)
		}
		blocks = append(blocks, &cb)
	}
	return state, blocks, sc.Err()
}

// AppendBlock 追加已确认区块到 blocks.jsonl 并刷新 state.json 快照
func AppendBlock(dataDir string, cb *CommittedBlock, state *State) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(blocksPath(dataDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	b, err := json.Marshal(cb)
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
