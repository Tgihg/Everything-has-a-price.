package node

import (
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/types"
)

func voteEvidence(t *testing.T, key *KeyFile, height int64, hashA, hashB string) *DoubleSignEvidence {
	t.Helper()
	sign := func(hash string) (string, string) {
		v := &Vote{Height: height, BlockHash: hash, Voter: key.Address}
		edSig, mlSig, err := key.SignHybrid(v.SignBytes())
		if err != nil {
			t.Fatal(err)
		}
		return edSig, mlSig
	}
	sigA, mlSigA := sign(hashA)
	sigB, mlSigB := sign(hashB)
	round := int64(0)
	return &DoubleSignEvidence{
		Kind: "vote", Validator: key.Address, Height: height, Round: &round,
		HashA: hashA, HashB: hashB,
		PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex,
		SigAHex: sigA, MLDSASigAHex: mlSigA, SigBHex: sigB, MLDSASigBHex: mlSigB,
	}
}

func TestDoubleSignSlash(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	g.ValSetDelayBlocks = 3
	g.UnbondingBlocks = 5
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	s := GenesisState(g)
	victim := valKeys[3]
	applyTestBlock(t, s, keys) // height 1

	ev := voteEvidence(t, victim, 1, "aaaa", "bbbb")
	if err := ev.Verify(); err != nil {
		t.Fatalf("valid evidence rejected: %v", err)
	}
	evTx, err := SignEvidenceTx(team, ev, 0, 0) // 免手续费
	if err != nil {
		t.Fatal(err)
	}
	applyTestBlock(t, s, keys, evTx) // height 2 执行罚没

	st := s.Stakes[victim.Address]
	if st == nil {
		t.Fatal("victim stake missing after slash")
	}
	// 罚 5%：12000 -> 11400 MK，剩余进入解绑（结束高度 2+5=7）
	if st.AmountUMK != 11_400_000_000 {
		t.Errorf("stake after slash = %d umk, want 11400 MK", st.AmountUMK)
	}
	if !st.Unbonding || st.UnbondEndHeight != 7 {
		t.Errorf("victim should be unbonding until 7, got %+v", st)
	}
	if st.TotalSlashedUMK != 600_000_000 || s.TotalSlashedUMK != 600_000_000 {
		t.Errorf("total slashed = %d/%d, want 600 MK", st.TotalSlashedUMK, s.TotalSlashedUMK)
	}
	// 举报奖励 10% = 60 MK 给 team，其余 540 MK 销毁
	if s.Balances[team.Address] != types.PremineTeamUMK-4*types.ValidatorMinStakeUMK+60_000_000 {
		t.Errorf("reporter balance = %d, want premine + 60 MK", s.Balances[team.Address])
	}
	if s.TotalBurnedUMK != 540_000_000 {
		t.Errorf("burned = %d, want 540 MK", s.TotalBurnedUMK)
	}
	if !s.Tombstoned[victim.Address] {
		t.Error("double-signer must be tombstoned")
	}
	if SetContains(s.CandidateSet(), victim.Address) {
		t.Error("slashed validator must leave candidate set immediately")
	}
	// 活跃集按延迟机制在 2+3=5 生效移除
	if !SetContains(s.ValidatorSetFor(4), victim.Address) {
		t.Error("set removal must respect valset delay")
	}
	if SetContains(s.ValidatorSetFor(5), victim.Address) || len(s.ValidatorSetFor(5)) != 3 {
		t.Error("slashed validator should leave set at height 5 (size 3)")
	}
	// 同一证据重复提交不得重复罚没
	dupTx, _ := SignEvidenceTx(team, ev, 0, 1)
	if err := s.CheckTxAgainst(dupTx); err == nil {
		t.Error("duplicate evidence should be rejected")
	}
	// 解绑期满返还剩余 11400 MK，之后除名者不得再质押
	for s.Height < 7 {
		applyTestBlock(t, s, keys)
	}
	if _, ok := s.Stakes[victim.Address]; ok {
		t.Error("stake should be returned after unbonding")
	}
	if s.Balances[victim.Address] < 11_400_000_000 {
		t.Errorf("victim balance = %d, want >= 11400 MK returned", s.Balances[victim.Address])
	}
	restake, _ := SignStakeTx(victim, "victim", types.ValidatorMinStakeUMK, types.MinFeeUMK, 0)
	if err := s.CheckTxAgainst(restake); err == nil {
		t.Error("tombstoned validator must not stake again")
	}
	// 链继续出块（3 人集）
	for s.Height < 10 {
		applyTestBlock(t, s, keys)
	}
}

func TestEvidenceRejectsForged(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	s := GenesisState(g)
	victim := valKeys[0]

	// 同哈希不是双签
	same := voteEvidence(t, victim, 1, "aaaa", "aaaa")
	if err := same.Verify(); err == nil {
		t.Error("same-hash evidence should be rejected")
	}
	// 篡改签名
	tampered := voteEvidence(t, victim, 1, "aaaa", "bbbb")
	sigBytes, _ := hex.DecodeString(tampered.SigAHex)
	sigBytes[0] ^= 0xff
	tampered.SigAHex = hex.EncodeToString(sigBytes)
	if err := tampered.Verify(); err == nil {
		t.Error("tampered signature evidence should be rejected")
	}
	// 不同高度的签名冒充同高度（签名消息含高度，验签不过）
	otherHeight := voteEvidence(t, victim, 2, "aaaa", "bbbb")
	otherHeight.Height = 1
	if err := otherHeight.Verify(); err == nil {
		t.Error("evidence signed for another height should be rejected")
	}
	// 缺 ML-DSA 签名
	noML := voteEvidence(t, victim, 1, "aaaa", "bbbb")
	noML.MLDSASigBHex = ""
	if err := noML.Verify(); err == nil {
		t.Error("evidence missing ML-DSA signature should be rejected")
	}
	// 没质押的账户：证据本身验签过，但状态层拒绝（无可罚）
	alice, _ := GenerateKey("alice")
	aliceEv := voteEvidence(t, alice, 1, "aaaa", "bbbb")
	if err := aliceEv.Verify(); err != nil {
		t.Fatalf("alice evidence should verify: %v", err)
	}
	aliceTx, _ := SignEvidenceTx(team, aliceEv, 0, 0)
	s.Height = 1 // 证据高度不超前
	if err := s.CheckTxAgainst(aliceTx); err == nil {
		t.Error("evidence against non-staker should be rejected by state")
	}
	// 未来高度证据拒绝
	futureEv := voteEvidence(t, victim, 100, "aaaa", "bbbb")
	futureTx, _ := SignEvidenceTx(team, futureEv, 0, 0)
	if err := s.CheckTxAgainst(futureTx); err == nil {
		t.Error("future-height evidence should be rejected")
	}
}

func TestProposalDoubleSignSelfReport(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	s := GenesisState(g)
	s.Height = 1
	victim := valKeys[1]
	sign := func(hash string) (string, string) {
		b := &Block{Height: 1, Hash: hash}
		edSig, mlSig, err := victim.SignHybrid(b.SignBytes())
		if err != nil {
			t.Fatal(err)
		}
		return edSig, mlSig
	}
	sigA, mlSigA := sign("cccc")
	sigB, mlSigB := sign("dddd")
	round := int64(0)
	ev := &DoubleSignEvidence{
		Kind: "proposal", Validator: victim.Address, Height: 1, Round: &round,
		HashA: "cccc", HashB: "dddd",
		PubKeyHex: victim.PubKeyHex, MLDSAPubKeyHex: victim.MLDSAPubHex,
		SigAHex: sigA, MLDSASigAHex: mlSigA, SigBHex: sigB, MLDSASigBHex: mlSigB,
	}
	// 自己举报自己也照常：奖励 60 MK 回到自己账上
	evTx, _ := SignEvidenceTx(victim, ev, 0, 0)
	balBefore := s.Balances[victim.Address]
	if err := s.applyTx(evTx, valKeys[0].Address, 2); err != nil {
		t.Fatal(err)
	}
	if s.Balances[victim.Address] != balBefore+60_000_000 {
		t.Errorf("self-report reward: balance delta = %d, want 60 MK",
			s.Balances[victim.Address]-balBefore)
	}
	if s.Stakes[victim.Address].AmountUMK != 11_400_000_000 {
		t.Error("proposal double-sign should slash 5%")
	}
}

func TestDowntimeJailAndUnjail(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	g.DowntimeWindowBlocks = 4
	g.DowntimeMissThresholdBps = 5000
	g.JailBlocks = 6
	g.ValSetDelayBlocks = 2
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	victim := valKeys[3]

	run := func() *State {
		s := GenesisState(g)
		s.Balances[victim.Address] += 1_000_000 // 手续费
		applyTestBlock(t, s, keys)              // height 1
		// victim 持续离线：每块 prev_voters 不含 victim
		for s.Height < 5 {
			var prev []string
			for _, v := range s.ValidatorSetFor(s.Height) {
				if v.Address != victim.Address {
					prev = append(prev, v.Address)
				}
			}
			sort.Strings(prev)
			applyTestBlockPrev(t, s, keys, prev)
		}
		return s
	}
	s := run()
	// 确定性：同一批区块重放得出一致结论
	s2 := run()
	if s.Stakes[victim.Address].Jailed != s2.Stakes[victim.Address].Jailed ||
		s.Stakes[victim.Address].MissedBlocks != s2.Stakes[victim.Address].MissedBlocks ||
		s.Height != s2.Height {
		t.Error("downtime accounting must be deterministic across replay")
	}

	// 窗口 4 块全错过（记账到 height 5 时窗口填满）-> 监禁至 5+6=11，不罚没
	st := s.Stakes[victim.Address]
	if !st.Jailed || st.JailEndHeight != 11 {
		t.Fatalf("victim should be jailed until 11, got %+v", st)
	}
	if st.AmountUMK != types.ValidatorMinStakeUMK || st.TotalSlashedUMK != 0 {
		t.Error("downtime jail must not slash stake")
	}
	if st.MissedBlocks != 4 {
		t.Errorf("missed blocks = %d, want 4", st.MissedBlocks)
	}
	if SetContains(s.CandidateSet(), victim.Address) {
		t.Error("jailed validator must leave candidate set")
	}
	if SetContains(s.ValidatorSetFor(7), victim.Address) || len(s.ValidatorSetFor(7)) != 3 {
		t.Error("jailed validator should leave set at height 7 (delay 2)")
	}
	// 监禁未满 unjail 被拒
	unjail, _ := SignUnjailTx(victim, types.MinFeeUMK, 0)
	if err := s.CheckTxAgainst(unjail); err == nil {
		t.Error("unjail before jail end should be rejected")
	}
	// 出块到 height 10（全员投票名单），height 11 提交 unjail
	for s.Height < 10 {
		applyTestBlock(t, s, keys)
	}
	if err := s.CheckTxAgainst(unjail); err != nil {
		t.Fatalf("unjail at jail end should be allowed: %v", err)
	}
	applyTestBlock(t, s, keys, unjail) // height 11
	if s.Stakes[victim.Address].Jailed {
		t.Error("validator should be unjailed")
	}
	if !SetContains(s.CandidateSet(), victim.Address) {
		t.Error("unjailed validator with >=12000 MK should be candidate again")
	}
	if !SetContains(s.ValidatorSetFor(13), victim.Address) || len(s.ValidatorSetFor(13)) != 4 {
		t.Error("unjailed validator should rejoin set at height 13 (delay 2)")
	}
	for s.Height < 14 {
		applyTestBlock(t, s, keys)
	}
	// 未监禁时 unjail 被拒
	again, _ := SignUnjailTx(victim, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(again); err == nil {
		t.Error("unjail when not jailed should be rejected")
	}
}

// TestDoubleSignAutoEvidenceIntegration 集成：节点收到冲突投票后自动构造
// 证据上链罚没，验证者被移出集，链继续出块
func TestDoubleSignAutoEvidenceIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	g, valKeys, _ := testGenesis(t, 4)
	g.ValSetDelayBlocks = 3
	base := t.TempDir()
	ports := []int{36721, 36722, 36723, 36724}
	addr := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", ports[i]) }
	nodes := make([]*Node, 4)
	for i := range nodes {
		var peers []string
		for j := range ports {
			if j != i {
				peers = append(peers, addr(j))
			}
		}
		n, err := NewNode(Config{
			Genesis: g, Key: valKeys[i], Listen: addr(i), Peers: peers,
			DataDir:   filepath.Join(base, valKeys[i].Name),
			BlockTime: 200 * time.Millisecond,
			Logger:    log.New(io.Discard, "", 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Start(); err != nil {
			t.Fatal(err)
		}
		nodes[i] = n
	}
	defer func() {
		for _, n := range nodes {
			n.Stop()
		}
	}()
	for _, n := range nodes {
		waitHeight(t, n, 3, 20*time.Second)
	}

	// 模拟 val4 双签：对同一高度签两个不同哈希的投票，送到 val1 节点
	victim := valKeys[3]
	h := nodes[0].Height()
	for _, hash := range []string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	} {
		v := &Vote{Height: h, BlockHash: hash, Voter: victim.Address,
			PubKeyHex: victim.PubKeyHex, MLDSAPubKeyHex: victim.MLDSAPubHex}
		edSig, mlSig, err := victim.SignHybrid(v.SignBytes())
		if err != nil {
			t.Fatal(err)
		}
		v.SigHex, v.MLDSASigHex = edSig, mlSig
		nodes[0].onVote(v)
	}

	// 证据自动上链：罚没 600 MK、除名
	pollUntil(t, "victim slashed and tombstoned", 30*time.Second, func() bool {
		nodes[1].mu.Lock()
		defer nodes[1].mu.Unlock()
		return nodes[1].state.Tombstoned[victim.Address] &&
			nodes[1].state.TotalSlashedUMK == 600_000_000
	})
	// 集变更延迟后 val4 被移出，集变 3 人
	pollUntil(t, "valset size 3 without victim", 30*time.Second, func() bool {
		return nodes[1].valSetSize() == 3 && !nodes[1].inValSet(victim.Address)
	})
	// 链继续出块
	h2 := nodes[1].Height()
	waitHeight(t, nodes[1], h2+5, 20*time.Second)
	// 举报人（val1）拿到 60 MK 奖励（余额含出块奖励，至少 60）
	if bal, _ := nodes[0].Balance(valKeys[0].Address); bal < 60_000_000 {
		t.Errorf("reporter balance = %d, want >= 60 MK reward", bal)
	}
}
