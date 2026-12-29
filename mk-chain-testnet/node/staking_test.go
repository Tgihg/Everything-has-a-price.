package node

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

// applyTestBlock 按当前生效集选提议者、签名并应用一个区块（单元测试用）
// 默认上一高度全员投票（不触发离线监禁）；需要模拟离线时用 applyTestBlockPrev
func applyTestBlock(t *testing.T, s *State, keys map[string]*KeyFile, txs ...*Tx) *Block {
	t.Helper()
	h := s.Height + 1
	var prevVoters []string
	if h > 1 {
		for _, v := range s.ValidatorSetFor(h - 1) {
			prevVoters = append(prevVoters, v.Address)
		}
		sort.Strings(prevVoters)
	}
	return applyTestBlockPrev(t, s, keys, prevVoters, txs...)
}

func applyTestBlockPrev(t *testing.T, s *State, keys map[string]*KeyFile, prevVoters []string, txs ...*Tx) *Block {
	t.Helper()
	h := s.Height + 1
	set := s.ValidatorSetFor(h)
	proposer := ProposerForSet(set, h, 0)
	key := keys[proposer.Address]
	if key == nil {
		t.Fatalf("no key for proposer %s", proposer.Address)
	}
	b := &Block{
		Height: h, Round: 0, PrevHash: s.LastHash, Timestamp: 1766793600 + h*2,
		Proposer: proposer.Address, RewardUMK: keeper.BlockReward(h),
		PrevVoters: prevVoters, Txs: txs,
	}
	b.Hash = b.ComputeHash()
	edSig, mlSig, err := key.SignHybrid(b.SignBytes())
	if err != nil {
		t.Fatal(err)
	}
	b.ProposerSig, b.ProposerMLDSASig = edSig, mlSig
	if err := s.ValidateAndApplyBlock(b); err != nil {
		t.Fatalf("apply block %d: %v", h, err)
	}
	return b
}

func TestStakeDelayAndCandidate(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	g.ValSetDelayBlocks = 3
	g.UnbondingBlocks = 5
	alice, _ := GenerateKey("alice")
	keys := map[string]*KeyFile{alice.Address: alice}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	s := GenesisState(g)

	// team 转 20000 MK 给 alice
	fund, _ := SignTx(team, alice.Address, 20_000_000_000, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, fund) // height 1

	// alice 质押 11999 MK：未达门槛，不进候选集
	stake1, _ := SignStakeTx(alice, "alice", 11_999_000_000, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, stake1) // height 2
	if SetContains(s.CandidateSet(), alice.Address) {
		t.Error("stake below 12000 MK should not be candidate")
	}
	if s.Balances[alice.Address] != 20_000_000_000-11_999_000_000-types.MinFeeUMK {
		t.Errorf("alice balance after stake = %d", s.Balances[alice.Address])
	}

	// 追加质押 1 MK 达到 12000：进候选集，但延迟 3 块才生效
	stake2, _ := SignStakeTx(alice, "alice", 1_000_000, types.MinFeeUMK, 1)
	applyTestBlock(t, s, keys, stake2) // height 3，排期 height 6 生效
	if !SetContains(s.CandidateSet(), alice.Address) {
		t.Error("stake = 12000 MK should be candidate")
	}
	if SetContains(s.ValidatorSetFor(5), alice.Address) {
		t.Error("validator set change must not take effect before delay")
	}
	if !SetContains(s.ValidatorSetFor(6), alice.Address) {
		t.Error("validator set change should take effect at height 6")
	}
	if len(s.ValidatorSetFor(6)) != 5 {
		t.Errorf("set size at 6 = %d, want 5", len(s.ValidatorSetFor(6)))
	}
	// quorum 随集合变化：4 人需 3 票，5 人需 4 票
	if QuorumReached(3, 5) {
		t.Error("3/5 must not reach quorum")
	}
	if !QuorumReached(4, 5) {
		t.Error("4/5 must reach quorum")
	}
	// 继续出块到高度 8，新集下提议轮转正常
	for s.Height < 8 {
		applyTestBlock(t, s, keys)
	}
}

func TestCandidateTop14(t *testing.T) {
	g, _, _ := testGenesis(t, 4)
	s := GenesisState(g)
	// MaxValidators+1 个候选，质押额递增；最小的应被挤出上限
	var smallest string
	for i := 0; i < types.MaxValidators+1; i++ {
		k, _ := GenerateKey(fmt.Sprintf("cand%d", i))
		amt := types.ValidatorMinStakeUMK + int64(i)*1_000_000
		s.Stakes[k.Address] = &StakeInfo{AmountUMK: amt, PubKeyHex: k.PubKeyHex, MLDSAPubHex: k.MLDSAPubHex, Name: k.Name}
		if i == 0 {
			smallest = k.Address
		}
	}
	set := s.CandidateSet()
	if len(set) != types.MaxValidators {
		t.Fatalf("candidate set = %d, want %d", len(set), types.MaxValidators)
	}
	if SetContains(set, smallest) {
		t.Error("smallest staker should be excluded beyond top 14")
	}
}

func TestUnstakeUnbonding(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	g.ValSetDelayBlocks = 3
	g.UnbondingBlocks = 5
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	s := GenesisState(g)
	val1 := valKeys[0]
	// 先出 2 块让 val1 有余额付手续费（奖励轮流，未必轮到 val1，直接给余额）
	s.Balances[val1.Address] += 1_000_000
	balBefore := s.Balances[val1.Address]

	unstake, _ := SignUnstakeTx(val1, types.MinFeeUMK, 0)
	applyTestBlock(t, s, keys, unstake) // height 1，解绑结束 height 6，集变更 height 4 生效
	st := s.Stakes[val1.Address]
	if st == nil || !st.Unbonding || st.UnbondEndHeight != 6 {
		t.Fatalf("stake after unstake = %+v", st)
	}
	if SetContains(s.CandidateSet(), val1.Address) {
		t.Error("unbonding validator must leave candidate set")
	}
	if !SetContains(s.ValidatorSetFor(3), val1.Address) {
		t.Error("set change must be delayed (still in set at height 3)")
	}
	if SetContains(s.ValidatorSetFor(4), val1.Address) {
		t.Error("validator should leave set at height 4")
	}
	if len(s.ValidatorSetFor(4)) != 3 {
		t.Errorf("set size at 4 = %d, want 3", len(s.ValidatorSetFor(4)))
	}
	// 解绑期内重复退出 / 质押应被拒
	again, _ := SignUnstakeTx(val1, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(again); err == nil {
		t.Error("double unstake should be rejected")
	}
	restake, _ := SignStakeTx(val1, "val1", 1_000_000, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(restake); err == nil {
		t.Error("stake while unbonding should be rejected")
	}
	// 出块到高度 6：质押币返还
	for s.Height < 6 {
		applyTestBlock(t, s, keys)
	}
	if _, ok := s.Stakes[val1.Address]; ok {
		t.Error("stake should be removed after unbonding matures")
	}
	// 余额 = 之前 - 手续费 + 12000 MK 返还 + 期间可能拿到的出块奖励/手续费分成（>=）
	if s.Balances[val1.Address] < balBefore-types.MinFeeUMK+types.ValidatorMinStakeUMK {
		t.Errorf("val1 balance after unbonding = %d, want >= %d",
			s.Balances[val1.Address], balBefore-types.MinFeeUMK+types.ValidatorMinStakeUMK)
	}
	// 退出后链继续出块（3 人集，quorum 3）
	for s.Height < 10 {
		applyTestBlock(t, s, keys)
	}
}

// TestTxIndexAfterRestart 回归：已确认交易在节点重启（区块重放）后 /tx?id= 必须能查到
func TestTxIndexAfterRestart(t *testing.T) {
	g, valKeys, team := testGenesis(t, 1)
	alice, _ := GenerateKey("alice")
	dir := t.TempDir()
	s := GenesisState(g)
	tx, _ := SignTx(team, alice.Address, 3_000_000, types.MinFeeUMK, 0)
	keys := map[string]*KeyFile{valKeys[0].Address: valKeys[0]}
	b := applyTestBlock(t, s, keys, tx)
	vote := &Vote{Height: b.Height, BlockHash: b.Hash, Voter: valKeys[0].Address, PubKeyHex: valKeys[0].PubKeyHex, MLDSAPubKeyHex: valKeys[0].MLDSAPubHex}
	edSig, mlSig, err := valKeys[0].SignHybrid(vote.SignBytes())
	if err != nil {
		t.Fatal(err)
	}
	vote.SigHex, vote.MLDSASigHex = edSig, mlSig
	if err := AppendBlock(dir, &CommittedBlock{Block: b, Votes: []*Vote{vote}}, s); err != nil {
		t.Fatal(err)
	}
	// 新节点从同一数据目录加载（模拟重启）
	n, err := NewNode(Config{Genesis: g, Key: valKeys[0], DataDir: dir, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.apiHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/tx?id=" + tx.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != 200 || body["status"] != "confirmed" || body["height"].(float64) != 1 {
		t.Errorf("GET /tx after restart code=%d body=%v", resp.StatusCode, body)
	}
}

func pollUntil(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func (n *Node) valSetSize() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.state.ValidatorSetFor(n.state.Height + 1))
}

func (n *Node) inValSet(addr string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return SetContains(n.state.ValidatorSetFor(n.state.Height+1), addr)
}

// TestDynamicValidatorJoinLeave 集成：4 创世验证者 + 第 5 节点质押加入提议，
// 然后创世验证者退出解绑、币返还，链不停摆
func TestDynamicValidatorJoinLeave(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	g, valKeys, team := testGenesis(t, 4)
	g.ValSetDelayBlocks = 3
	g.UnbondingBlocks = 12
	val5, _ := GenerateKey("val5")
	allKeys := append(append([]*KeyFile{}, valKeys...), val5)
	base := t.TempDir()
	ports := []int{36711, 36712, 36713, 36714, 36715}
	addr := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", ports[i]) }
	nodes := make([]*Node, 5)
	for i := range nodes {
		var peers []string
		for j := range ports {
			if j != i {
				peers = append(peers, addr(j))
			}
		}
		n, err := NewNode(Config{
			Genesis: g, Key: allKeys[i], Listen: addr(i), Peers: peers,
			DataDir:   filepath.Join(base, allKeys[i].Name),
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
	for _, n := range nodes[:4] {
		waitHeight(t, n, 3, 20*time.Second)
	}

	// team 转 20000 MK 给 val5
	_, teamNonce := nodes[0].Balance(team.Address)
	fund, _ := SignTx(team, val5.Address, 20_000_000_000, types.MinFeeUMK, teamNonce)
	if err := nodes[4].SubmitTx(fund); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, "val5 funded", 20*time.Second, func() bool {
		bal, _ := nodes[4].Balance(val5.Address)
		return bal >= 20_000_000_000
	})

	// val5 质押 12000 成为第 5 验证者（延迟 3 块生效）
	_, v5Nonce := nodes[4].Balance(val5.Address)
	stake, _ := SignStakeTx(val5, "val5", types.ValidatorMinStakeUMK, types.MinFeeUMK, v5Nonce)
	if err := nodes[4].SubmitTx(stake); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, "valset size 5", 30*time.Second, func() bool {
		return nodes[0].valSetSize() == 5 && nodes[0].inValSet(val5.Address)
	})
	// val5 开始提议出块
	pollUntil(t, "val5 proposes a block", 30*time.Second, func() bool {
		nodes[4].mu.Lock()
		defer nodes[4].mu.Unlock()
		for _, cb := range nodes[4].blocks {
			if cb.Block.Proposer == val5.Address {
				return true
			}
		}
		return false
	})

	// 创世验证者 val1 退出
	val1 := valKeys[0]
	_, v1Nonce := nodes[0].Balance(val1.Address)
	unstake, _ := SignUnstakeTx(val1, types.MinFeeUMK, v1Nonce)
	if err := nodes[0].SubmitTx(unstake); err != nil {
		t.Fatal(err)
	}
	pollUntil(t, "val1 leaves set, size 4", 30*time.Second, func() bool {
		return nodes[1].valSetSize() == 4 && !nodes[1].inValSet(val1.Address)
	})
	// 链继续出块
	h := nodes[1].Height()
	waitHeight(t, nodes[1], h+5, 20*time.Second)
	// 解绑期满（12 块）质押币返还：val1 质押记录消失，余额含 12000
	pollUntil(t, "val1 unbonding matured", 30*time.Second, func() bool {
		nodes[0].mu.Lock()
		defer nodes[0].mu.Unlock()
		_, ok := nodes[0].state.Stakes[val1.Address]
		return !ok && nodes[0].state.Balances[val1.Address] >= types.ValidatorMinStakeUMK
	})
}
