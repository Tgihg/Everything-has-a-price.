package node

import (
	"fmt"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/types"
)

func testGenesis(t *testing.T, nVal int) (*Genesis, []*KeyFile, *KeyFile) {
	t.Helper()
	g := &Genesis{ChainID: types.ChainID, ChainName: types.ChainName, Allocations: map[string]int64{}}
	var valKeys []*KeyFile
	for i := 1; i <= nVal; i++ {
		k, err := GenerateKey(fmt.Sprintf("val%d", i))
		if err != nil {
			t.Fatal(err)
		}
		valKeys = append(valKeys, k)
		g.Validators = append(g.Validators, GenesisValidator{
			Name: k.Name, Address: k.Address, PubKeyHex: k.PubKeyHex, MLDSAPubHex: k.MLDSAPubHex,
			StakeUMK: types.ValidatorMinStakeUMK,
		})
	}
	team, err := GenerateKey("team")
	if err != nil {
		t.Fatal(err)
	}
	airdrop, _ := GenerateKey("airdrop")
	liquidity, _ := GenerateKey("liquidity")
	g.Allocations[team.Address] = types.PremineTeamUMK - int64(nVal)*types.ValidatorMinStakeUMK
	g.Allocations[airdrop.Address] = types.PremineAirdropUMK
	g.Allocations[liquidity.Address] = types.PremineLiquidityUMK
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	return g, valKeys, team
}

func TestTxSignAndFeeSplit(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	alice, _ := GenerateKey("alice")
	state := GenesisState(g)
	// team 转 2 MK 给 alice，手续费 0.1 MK
	tx, err := SignTx(team, alice.Address, 2_000_000, 100_000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.VerifyBasic(); err != nil {
		t.Fatal(err)
	}
	proposer := valKeys[0].Address
	if err := state.applyTx(tx, proposer, 1); err != nil {
		t.Fatal(err)
	}
	if state.Balances[alice.Address] != 2_000_000 {
		t.Errorf("alice balance = %d, want 2000000", state.Balances[alice.Address])
	}
	// 手续费验证者分成先记入本块收入，块末与出块奖励一起分配为可领取收益
	if state.blockIncome != 90_000 {
		t.Errorf("proposer fee share (block income) = %d, want 90000 (90%%)", state.blockIncome)
	}
	if state.TotalBurnedUMK != 10_000 {
		t.Errorf("burned = %d, want 10000 (10%%)", state.TotalBurnedUMK)
	}
	// 篡改金额后签名应失效
	tx.AmountUMK = 3_000_000
	if err := tx.VerifyBasic(); err == nil {
		t.Error("tampered tx should fail signature check")
	}
	// nonce 重放应被拒
	replay, _ := SignTx(team, alice.Address, 1_000_000, 10_000, 0)
	if err := state.CheckTxAgainst(replay); err == nil {
		t.Error("replayed nonce should be rejected")
	}
	// 手续费低于 0.01 MK 应被拒（下限依赖高度/状态，在 CheckTxAgainst 校验；
	// 浮动基础费激活后下限为基础费，见 fee_upgrade_test.go）
	cheap, _ := SignTx(team, alice.Address, 1_000_000, types.MinFeeUMK-1, 1)
	if err := state.CheckTxAgainst(cheap); err == nil {
		t.Error("fee below minimum should be rejected")
	}
}

func TestQuorum(t *testing.T) {
	cases := []struct {
		votes, total int
		want         bool
	}{
		{3, 4, true}, {2, 4, false}, {4, 4, true},
		{2, 3, false}, // 2/3 不算"2/3 以上"
		{3, 3, true}, {1, 1, true}, {0, 4, false},
	}
	for _, c := range cases {
		if got := QuorumReached(c.votes, c.total); got != c.want {
			t.Errorf("QuorumReached(%d,%d)=%v want %v", c.votes, c.total, got, c.want)
		}
	}
}

func TestGenesisValidation(t *testing.T) {
	g, _, _ := testGenesis(t, 4)
	// 质押不足
	bad := *g
	bad.Validators = append([]GenesisValidator{}, g.Validators...)
	bad.Validators[0].StakeUMK = types.ValidatorMinStakeUMK - 1
	if err := bad.Validate(); err == nil {
		t.Error("stake below 12000 MK should be rejected")
	}
	// 预挖总额不对
	bad2 := *g
	bad2.Allocations = map[string]int64{}
	for k, v := range g.Allocations {
		bad2.Allocations[k] = v
	}
	for k := range bad2.Allocations {
		bad2.Allocations[k]++
		break
	}
	if err := bad2.Validate(); err == nil {
		t.Error("premine total mismatch should be rejected")
	}
}

func waitHeight(t *testing.T, n *Node, want int64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if n.Height() >= want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("node %s height %d, want >= %d after %s", n.cfg.Key.Name, n.Height(), want, timeout)
}

// TestFourNodeNetwork 本机 4 节点：连续出块、签名转账到账、杀一节点重启后同步追上
func TestFourNodeNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	g, valKeys, team := testGenesis(t, 4)
	base := t.TempDir()
	ports := []int{36701, 36702, 36703, 36704}
	addr := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", ports[i]) }
	peersOf := func(i int) []string {
		var ps []string
		for j := range ports {
			if j != i {
				ps = append(ps, addr(j))
			}
		}
		return ps
	}
	start := func(i int) *Node {
		n, err := NewNode(Config{
			Genesis: g, Key: valKeys[i], Listen: addr(i), Peers: peersOf(i),
			DataDir:   filepath.Join(base, fmt.Sprintf("val%d", i+1)),
			BlockTime: 300 * time.Millisecond,
			Logger:    log.New(io.Discard, "", 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Start(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	nodes := make([]*Node, 4)
	for i := range nodes {
		nodes[i] = start(i)
	}
	defer func() {
		for _, n := range nodes {
			if n != nil {
				n.Stop()
			}
		}
	}()

	// 连续出块：4 节点都到达高度 >= 5
	for _, n := range nodes {
		waitHeight(t, n, 5, 20*time.Second)
	}

	// 签名转账：team -> alice 3 MK，手续费 0.01 MK
	alice, _ := GenerateKey("alice")
	_, teamNonce := nodes[0].Balance(team.Address)
	tx, err := SignTx(team, alice.Address, 3_000_000, types.MinFeeUMK, teamNonce)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodes[1].SubmitTx(tx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		bal, _ := nodes[3].Balance(alice.Address)
		if bal == 3_000_000 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("alice balance on val4 = %d, want 3000000", bal)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 各节点状态一致（同一高度时余额一致；等高度对齐后比较 alice 余额）
	for _, n := range nodes {
		if bal, _ := n.Balance(alice.Address); bal != 3_000_000 {
			t.Errorf("node %s alice balance %d, want 3000000", n.cfg.Key.Name, bal)
		}
	}

	// 杀掉 val4，其余 3 节点继续出块（3/4 投票仍达 2/3 以上）
	nodes[3].Stop()
	stoppedAt := nodes[3].Height()
	nodes[3] = nil
	waitHeight(t, nodes[0], stoppedAt+4, 20*time.Second)

	// 重启 val4（同一数据目录），应从 peers 同步追上
	nodes[3] = start(3)
	waitHeight(t, nodes[3], stoppedAt+4, 20*time.Second)
	if bal, _ := nodes[3].Balance(alice.Address); bal != 3_000_000 {
		t.Errorf("restarted val4 alice balance %d, want 3000000", bal)
	}
	// 持久化：重启后高度不回退（已由 waitHeight 覆盖），且与 val1 高度差 <= 2
	h1, h4 := nodes[0].Height(), nodes[3].Height()
	if h1-h4 > 2 || h4-h1 > 2 {
		t.Errorf("height divergence val1=%d val4=%d", h1, h4)
	}
}
