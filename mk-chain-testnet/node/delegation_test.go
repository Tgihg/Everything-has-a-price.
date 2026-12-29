package node

import (
	"testing"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// setupDelegation 4 验证者 + alice 有 2000 MK，委托 1000 MK 给 valKeys[0]
// 返回状态、密钥表、alice、被委托验证者密钥、委托上链高度
func setupDelegation(t *testing.T) (*State, map[string]*KeyFile, *KeyFile, *KeyFile) {
	t.Helper()
	g, valKeys, team := testGenesis(t, 4)
	g.ValSetDelayBlocks = 3
	g.UnbondingBlocks = 5
	g.CommissionDelayBlocks = 3
	alice, _ := GenerateKey("alice")
	keys := map[string]*KeyFile{alice.Address: alice}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	s := GenesisState(g)
	fund, _ := SignTx(team, alice.Address, 2_000_000_000, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, fund) // h1
	del, _ := SignDelegateTx(alice, valKeys[0].Address, 1_000_000_000, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, del) // h2
	return s, keys, alice, valKeys[0]
}

func TestDelegateWeightAndRewardDistribution(t *testing.T) {
	s, keys, alice, val := setupDelegation(t)
	if s.DelegatedTotal(val.Address) != 1_000_000_000 {
		t.Fatalf("delegated total = %d, want 1000 MK", s.DelegatedTotal(val.Address))
	}
	if s.TotalWeight(val.Address) != types.ValidatorMinStakeUMK+1_000_000_000 {
		t.Fatalf("total weight = %d, want 13000 MK", s.TotalWeight(val.Address))
	}
	if s.Balances[alice.Address] != 2_000_000_000-1_000_000_000-types.MinFeeUMK {
		t.Fatalf("alice balance = %d", s.Balances[alice.Address])
	}

	// 直接测分配公式：收入 5 MK，佣金 10% = 0.5 MK，
	// 剩余 4.5 MK 按 12000:1000 分：alice = 4.5*1000/13000 = 0.346153 MK（向下取整）
	before := s.ClaimableReward(alice.Address, val.Address)
	valBefore := s.Stakes[val.Address].RewardUMK
	s.distributeProposerIncome(val.Address, 5_000_000)
	aliceShare := s.ClaimableReward(alice.Address, val.Address) - before
	wantAlice := int64(4_500_000) * 1_000_000_000 / 13_000_000_000 // 346153
	if aliceShare != wantAlice {
		t.Errorf("alice share = %d umk, want %d", aliceShare, wantAlice)
	}
	valShare := s.Stakes[val.Address].RewardUMK - valBefore
	if valShare+aliceShare != 5_000_000 {
		t.Errorf("distribution total = %d, want 5000000 (rounding dust to validator)", valShare+aliceShare)
	}
	// 验证者所得 = 佣金 500000 + 自质押份额 + 舍入余数
	wantSelf := int64(4_500_000) * 12_000_000_000 / 13_000_000_000
	if valShare < 500_000+wantSelf {
		t.Errorf("validator share = %d, want >= %d", valShare, 500_000+wantSelf)
	}

	// claim 领取到可用余额（扣手续费）
	claim, _ := SignClaimTx(alice, val.Address, types.MinFeeUMK, 1)
	balBefore := s.Balances[alice.Address]
	blk := applyTestBlock(t, s, keys, claim)
	// claim 领取全部累积收益（before 为委托后出块已累积部分）
	if s.Balances[alice.Address] != balBefore-types.MinFeeUMK+before+aliceShare {
		t.Errorf("alice balance after claim = %d, want %d", s.Balances[alice.Address], balBefore-types.MinFeeUMK+before+aliceShare)
	}
	// claim 所在块若恰由被委托验证者提议，块末分配会产生新的可领取收益
	wantClaimable := int64(0)
	if blk.Proposer == val.Address {
		income := blk.RewardUMK + types.MinFeeUMK*90/100
		rest := income - income*1000/10000
		wantClaimable = rest * 1_000_000_000 / 13_000_000_000
	}
	if got := s.ClaimableReward(alice.Address, val.Address); got != wantClaimable {
		t.Errorf("claimable after claim = %d, want %d", got, wantClaimable)
	}
}

func TestDelegateValidation(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	alice, _ := GenerateKey("alice")
	bob, _ := GenerateKey("bob") // 无自质押的普通账户
	keys := map[string]*KeyFile{alice.Address: alice, bob.Address: bob}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	s := GenesisState(g)
	fund, _ := SignTx(team, alice.Address, 2_000_000_000, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, fund)

	// 低于最低委托 1 MK 拒绝
	cheap, _ := SignDelegateTx(alice, valKeys[0].Address, 999_999, types.MinFeeUMK, 0)
	if err := s.CheckTxAgainst(cheap); err == nil {
		t.Error("delegation below 1 MK should be rejected")
	}
	// 委托给无自质押账户拒绝（防空壳验证者）
	shell, _ := SignDelegateTx(alice, bob.Address, 1_000_000_000, types.MinFeeUMK, 0)
	if err := s.CheckTxAgainst(shell); err == nil {
		t.Error("delegation to non-validator should be rejected")
	}
	// 委托给自己拒绝（签名校验层）
	self, _ := SignDelegateTx(valKeys[0], valKeys[0].Address, 1_000_000_000, types.MinFeeUMK, 0)
	if err := self.VerifyBasic(); err == nil {
		t.Error("self-delegation should be rejected")
	}
	// 正常委托后，超额取消委托拒绝
	del, _ := SignDelegateTx(alice, valKeys[0].Address, 1_000_000_000, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, del)
	over, _ := SignUndelegateTx(alice, valKeys[0].Address, 1_000_000_001, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(over); err == nil {
		t.Error("undelegate more than delegated should be rejected")
	}
}

func TestUndelegateUnbonding(t *testing.T) {
	s, keys, alice, val := setupDelegation(t) // 高度 2，解绑期 5 块
	undel, _ := SignUndelegateTx(alice, val.Address, 400_000_000, types.MinFeeUMK, 1)
	applyTestBlock(t, s, keys, undel) // h3，解绑至 h8
	if s.DelegatedTotal(val.Address) != 600_000_000 {
		t.Fatalf("delegated after undelegate = %d, want 600 MK", s.DelegatedTotal(val.Address))
	}
	if len(s.UnbondingDelegations[alice.Address]) != 1 {
		t.Fatalf("unbonding delegations = %d, want 1", len(s.UnbondingDelegations[alice.Address]))
	}
	balBefore := s.Balances[alice.Address]
	for s.Height < 7 {
		applyTestBlock(t, s, keys)
	}
	if s.Balances[alice.Address] != balBefore {
		t.Error("unbonding delegation returned too early")
	}
	applyTestBlock(t, s, keys) // h8 到期
	if s.Balances[alice.Address] != balBefore+400_000_000 {
		t.Errorf("alice balance after unbonding = %d, want %d", s.Balances[alice.Address], balBefore+400_000_000)
	}
}

func TestCommissionChangeDelay(t *testing.T) {
	s, keys, _, val := setupDelegation(t) // 高度 2，佣金延迟 3 块
	if s.Stakes[val.Address].CommissionBps != 1000 {
		t.Fatalf("default commission = %d, want 1000", s.Stakes[val.Address].CommissionBps)
	}
	set, _ := SignSetCommissionTx(val, 2000, types.MinFeeUMK, 0)
	// val 需要手续费余额
	s.Balances[val.Address] += 1_000_000
	applyTestBlock(t, s, keys, set) // h3，h6 生效
	if s.Stakes[val.Address].CommissionBps != 1000 {
		t.Error("commission must not change before delay")
	}
	for s.Height < 5 {
		applyTestBlock(t, s, keys)
	}
	if s.Stakes[val.Address].CommissionBps != 1000 {
		t.Error("commission changed too early")
	}
	applyTestBlock(t, s, keys) // h6 生效
	if s.Stakes[val.Address].CommissionBps != 2000 {
		t.Errorf("commission = %d, want 2000 after delay", s.Stakes[val.Address].CommissionBps)
	}
	// 超过 50% 上限拒绝
	over, _ := SignSetCommissionTx(val, 5001, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(over); err == nil {
		t.Error("commission above 50% should be rejected")
	}
}

func TestCandidateSortByTotalWeight(t *testing.T) {
	g, _, _ := testGenesis(t, 4)
	s := GenesisState(g)
	// 两个候选：A 自质押 12000+委托 5000=17000，B 自质押 16000 无委托
	// 直接验 CandidateSet 权重字段与排序逻辑：
	// 构造 MaxValidators+1 个候选，自质押相同，其中一个靠委托挤进前 14
	var boosted string
	for i := 0; i < types.MaxValidators+1; i++ {
		k, _ := GenerateKey("cand")
		s.Stakes[k.Address] = &StakeInfo{AmountUMK: types.ValidatorMinStakeUMK, PubKeyHex: k.PubKeyHex, MLDSAPubHex: k.MLDSAPubHex, Name: k.Name, CommissionBps: 1000}
		if i == 0 {
			boosted = k.Address
		}
	}
	delegator, _ := GenerateKey("delegator")
	s.Delegations = map[string]map[string]*Delegation{
		boosted: {delegator.Address: {AmountUMK: 5_000_000_000}},
	}
	set := s.CandidateSet()
	if len(set) != types.MaxValidators {
		t.Fatalf("candidate set = %d, want %d", len(set), types.MaxValidators)
	}
	found := false
	for _, v := range set {
		if v.Address == boosted {
			found = true
			if v.TotalWeightUMK != types.ValidatorMinStakeUMK+5_000_000_000 {
				t.Errorf("boosted weight = %d", v.TotalWeightUMK)
			}
		}
	}
	if !found {
		t.Error("validator boosted by delegation should be in top 14 by total weight")
	}
}

func TestSlashDelegationSharing(t *testing.T) {
	s, keys, alice, val := setupDelegation(t)
	// 构造 val 在高度 2 的双签投票证据（两个不同哈希都双签）
	mkVote := func(hash string) *Vote {
		v := &Vote{Height: 2, BlockHash: hash, Voter: val.Address, PubKeyHex: val.PubKeyHex, MLDSAPubKeyHex: val.MLDSAPubHex}
		ed, ml, err := val.SignHybrid(v.SignBytes())
		if err != nil {
			t.Fatal(err)
		}
		v.SigHex, v.MLDSASigHex = ed, ml
		return v
	}
	va := mkVote("aaaa")
	vb := mkVote("bbbb")
	round := int64(0)
	ev := &DoubleSignEvidence{
		Kind: "vote", Validator: val.Address, Height: 2, Round: &round, HashA: "aaaa", HashB: "bbbb",
		PubKeyHex: val.PubKeyHex, MLDSAPubKeyHex: val.MLDSAPubHex,
		SigAHex: va.SigHex, MLDSASigAHex: va.MLDSASigHex,
		SigBHex: vb.SigHex, MLDSASigBHex: vb.MLDSASigHex,
	}
	reporter := keys[alice.Address]
	evTx, _ := SignEvidenceTx(reporter, ev, 0, 1)
	balBefore := s.Balances[alice.Address]
	applyTestBlock(t, s, keys, evTx)
	// 自质押罚 600 MK，委托 1000 MK 罚 50 MK，总罚 650，举报奖励 65 MK
	if s.Stakes[val.Address].AmountUMK != types.ValidatorMinStakeUMK-600_000_000 {
		t.Errorf("validator self stake after slash = %d", s.Stakes[val.Address].AmountUMK)
	}
	del := s.Delegations[val.Address][alice.Address]
	if del.TotalSlashedUMK != 50_000_000 {
		t.Errorf("delegator slashed = %d, want 50 MK", del.TotalSlashedUMK)
	}
	if del.AmountUMK != 0 {
		t.Errorf("delegation should move to unbonding after slash, amount = %d", del.AmountUMK)
	}
	// 剩余委托 950 MK 进入解绑期
	if len(s.UnbondingDelegations[alice.Address]) != 1 ||
		s.UnbondingDelegations[alice.Address][0].AmountUMK != 950_000_000 {
		t.Errorf("unbonding delegation after slash = %+v", s.UnbondingDelegations[alice.Address])
	}
	if s.Balances[alice.Address] != balBefore+65_000_000 {
		t.Errorf("reporter reward: balance = %d, want %d", s.Balances[alice.Address], balBefore+65_000_000)
	}
	if s.TotalSlashedUMK != 650_000_000 {
		t.Errorf("total slashed = %d, want 650 MK", s.TotalSlashedUMK)
	}
	if !s.Tombstoned[val.Address] {
		t.Error("validator should be tombstoned")
	}
}

func TestValidatorExitMovesDelegations(t *testing.T) {
	s, keys, alice, val := setupDelegation(t)
	s.Balances[val.Address] += 1_000_000 // 手续费
	unstake, _ := SignUnstakeTx(val, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, unstake)
	if s.DelegatedTotal(val.Address) != 0 {
		t.Error("delegations should move to unbonding on validator exit")
	}
	if len(s.UnbondingDelegations[alice.Address]) != 1 ||
		s.UnbondingDelegations[alice.Address][0].AmountUMK != 1_000_000_000 {
		t.Errorf("unbonding delegations = %+v", s.UnbondingDelegations[alice.Address])
	}
	// 退出后不能再委托给它
	again, _ := SignDelegateTx(alice, val.Address, 1_000_000_000, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(again); err == nil {
		t.Error("delegation to unbonding validator should be rejected")
	}
}
