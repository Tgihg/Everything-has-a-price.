package node

import (
	"fmt"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/keeper"
)

// 2026-12-27 测试网停滞回归：验证者集 6 人需 5 票，4 节点在线时
// round 一路涨到 150+，第 5 个节点同步加入后 round 从 0 同速递增
// 永远对不齐；且跨轮次提议被误判双签生成证据。本文件锁定两个修复：
// (1) 轮次追赶 + 更高轮次改投；(2) 双签只认同高度同轮次。

func signedProposal(t *testing.T, g *Genesis, keys map[string]*KeyFile, s *State, height, round int64, ts int64) *Block {
	t.Helper()
	set := s.ValidatorSetFor(height)
	proposer := ProposerForSet(set, height, round)
	b := &Block{
		ChainID: g.ChainID, Height: height, Round: round, PrevHash: s.LastHash,
		Timestamp: ts, Proposer: proposer.Address, RewardUMK: keeper.BlockReward(height),
	}
	b.Hash = b.ComputeHash()
	ed, ml, err := keys[proposer.Address].SignHybrid(b.SignBytes())
	if err != nil {
		t.Fatal(err)
	}
	b.ProposerSig, b.ProposerMLDSASig = ed, ml
	return b
}

func signedVote(t *testing.T, key *KeyFile, height, round int64, hash string) *Vote {
	t.Helper()
	v := &Vote{Height: height, Round: round, BlockHash: hash, Voter: key.Address,
		PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex}
	ed, ml, err := key.SignHybrid(v.SignBytes())
	if err != nil {
		t.Fatal(err)
	}
	v.SigHex, v.MLDSASigHex = ed, ml
	return v
}

func evidenceInMempool(n *Node) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	cnt := 0
	for _, tx := range n.mempool {
		if tx.Kind() == TxEvidence {
			cnt++
		}
	}
	return cnt
}

// (a) round 落后节点收到高 round 合法提议能追赶并投票；
// (c) 伪造高 round（签名无效/超上限）不被采纳。
func TestRoundCatchUpFromProposalAndVote(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 6)
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	n, err := NewNode(Config{
		Genesis: g, Key: valKeys[0], Listen: "127.0.0.1:0",
		DataDir: t.TempDir(), Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 伪造提议：round 150 但签名篡改 -> 不追赶
	forged := signedProposal(t, g, keys, n.state, 1, 150, 1766793600)
	forged.ProposerSig = forged.ProposerSig[:len(forged.ProposerSig)-2] + "ff"
	n.onProposal(forged, nil)
	if n.round != 0 {
		t.Fatalf("forged proposal adopted: round=%d, want 0", n.round)
	}

	// 合法高 round 提议 -> 追赶到 150 并在该轮次投票
	b := signedProposal(t, g, keys, n.state, 1, 150, 1766793600)
	n.onProposal(b, nil)
	if n.round != 150 {
		t.Fatalf("round catch-up failed: round=%d, want 150", n.round)
	}
	if n.votedHeight != 1 || n.votedRound != 150 || n.votedHash != b.Hash {
		t.Fatalf("node should vote in caught-up round, voted h=%d r=%d hash=%s",
			n.votedHeight, n.votedRound, n.votedHash)
	}

	// 更高轮次新提议 -> 改投（旧轮次票不锁死）
	b2 := signedProposal(t, g, keys, n.state, 1, 151, 1766793602)
	n.onProposal(b2, nil)
	if n.round != 151 || n.votedRound != 151 || n.votedHash != b2.Hash {
		t.Fatalf("re-vote in higher round failed: round=%d votedRound=%d", n.round, n.votedRound)
	}

	// 伪造投票 round 300（签名无效）-> 不采纳
	badVote := signedVote(t, valKeys[1], 1, 300, b2.Hash)
	badVote.SigHex = badVote.SigHex[:len(badVote.SigHex)-2] + "ff"
	n.onVote(badVote)
	if n.round != 151 {
		t.Fatalf("forged vote adopted: round=%d, want 151", n.round)
	}

	// 合法投票 round 200 -> 追赶
	n.onVote(signedVote(t, valKeys[1], 1, 200, b2.Hash))
	if n.round != 200 {
		t.Fatalf("vote round catch-up failed: round=%d, want 200", n.round)
	}

	// 超上限的合法签名 round -> 拒绝采纳（防恶意天文 round）
	n.onVote(signedVote(t, valKeys[1], 1, 200+maxRoundJump+1, b2.Hash))
	if n.round != 200 {
		t.Fatalf("oversized round jump adopted: round=%d, want 200", n.round)
	}
}

// (b) 不同 round 提议/投票不产生证据；同 round 双签仍产生证据；
// 旧格式（无 round）证据与跨轮次拼凑证据被 Verify 拒绝。
func TestDoubleSignOnlySameRound(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	n, err := NewNode(Config{
		Genesis: g, Key: valKeys[0], Listen: "127.0.0.1:0",
		DataDir: t.TempDir(), Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	victim := valKeys[1]

	// 提议：同一提议者 round 5 与 round 6 提议不同区块（正常流程）
	mkProp := func(round int64, ts int64) *Block {
		b := &Block{ChainID: g.ChainID, Height: 1, Round: round, PrevHash: n.state.LastHash,
			Timestamp: ts, Proposer: victim.Address, RewardUMK: keeper.BlockReward(1)}
		b.Hash = b.ComputeHash()
		ed, ml, err := victim.SignHybrid(b.SignBytes())
		if err != nil {
			t.Fatal(err)
		}
		b.ProposerSig, b.ProposerMLDSASig = ed, ml
		return b
	}
	n.recordProposalForEvidence(mkProp(5, 1766793600))
	n.recordProposalForEvidence(mkProp(6, 1766793602))
	// 投票：同一投票者 round 5 投 A、round 6 投 B（正常改投）
	n.recordVoteForEvidence(signedVote(t, victim, 1, 5, "aaaa"))
	n.recordVoteForEvidence(signedVote(t, victim, 1, 6, "bbbb"))
	if cnt := evidenceInMempool(n); cnt != 0 {
		t.Fatalf("cross-round proposals/votes generated %d evidence txs, want 0", cnt)
	}

	// 同 round 双签提议 -> 证据
	n.recordProposalForEvidence(mkProp(5, 1766793700))
	if cnt := evidenceInMempool(n); cnt != 1 {
		t.Fatalf("same-round proposal double-sign: evidence txs=%d, want 1", cnt)
	}
	// 同 round 双签投票 -> 再一份证据（不同 kind，ID 同为 validator|height，
	// 第二份会因 mempool 已有同 ID 证据被 submitEvidence 去重，仍为 1）
	n.recordVoteForEvidence(signedVote(t, victim, 1, 5, "cccc"))
	if cnt := evidenceInMempool(n); cnt != 1 {
		t.Fatalf("same-round vote double-sign: evidence txs=%d, want 1 (dedup by ID)", cnt)
	}

	// Verify 层：跨轮次签名拼证据（声明 round 5、一份签名属 round 6）拒绝
	round5 := int64(5)
	va := signedVote(t, victim, 1, 5, "aaaa")
	vb := signedVote(t, victim, 1, 6, "bbbb")
	cross := &DoubleSignEvidence{
		Kind: "vote", Validator: victim.Address, Height: 1, Round: &round5,
		HashA: "aaaa", HashB: "bbbb",
		PubKeyHex: victim.PubKeyHex, MLDSAPubKeyHex: victim.MLDSAPubHex,
		SigAHex: va.SigHex, MLDSASigAHex: va.MLDSASigHex,
		SigBHex: vb.SigHex, MLDSASigBHex: vb.MLDSASigHex,
	}
	if err := cross.Verify(); err == nil {
		t.Error("cross-round evidence should be rejected")
	}
	// 旧格式证据（无 round 字段）拒绝
	old := *cross
	old.Round = nil
	if err := old.Verify(); err == nil {
		t.Error("old-format evidence without round should be rejected")
	}
	// 同轮次证据 Verify 通过
	vc := signedVote(t, victim, 1, 5, "bbbb")
	same := &DoubleSignEvidence{
		Kind: "vote", Validator: victim.Address, Height: 1, Round: &round5,
		HashA: "aaaa", HashB: "bbbb",
		PubKeyHex: victim.PubKeyHex, MLDSAPubKeyHex: victim.MLDSAPubHex,
		SigAHex: va.SigHex, MLDSASigAHex: va.MLDSASigHex,
		SigBHex: vc.SigHex, MLDSASigBHex: vc.MLDSASigHex,
	}
	if err := same.Verify(); err != nil {
		t.Errorf("same-round evidence should verify: %v", err)
	}
}

// 集成复现停滞场景：6 验证者集需 5 票，先起 4 节点（凑不齐 quorum，
// round 持续攀升），再加入第 5 节点（round 从 0 开始），应追赶对齐
// 并持续出块；第 6 验证者始终缺席。
func TestStallRecoverySixValidatorsFiveNodes(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	g, valKeys, _ := testGenesis(t, 6)
	base := t.TempDir()
	ports := []int{36811, 36812, 36813, 36814, 36815, 36816}
	addr := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", ports[i]) }
	start := func(i int) *Node {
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
		return n
	}

	// 先起 4 节点：4 票 < 5 quorum，高度不动、round 攀升
	nodes := make([]*Node, 0, 5)
	for i := 0; i < 4; i++ {
		nodes = append(nodes, start(i))
	}
	defer func() {
		for _, n := range nodes {
			n.Stop()
		}
	}()
	pollUntil(t, "round climbs while stalled", 20*time.Second, func() bool {
		nodes[0].mu.Lock()
		defer nodes[0].mu.Unlock()
		return nodes[0].round >= 10
	})
	if h := nodes[0].Height(); h != 0 {
		t.Fatalf("4/6 votes must not commit, height=%d", h)
	}

	// 第 5 节点加入（round 从 0 开始）：追赶后凑齐 5 票持续出块
	nodes = append(nodes, start(4))
	for _, n := range nodes {
		waitHeight(t, n, 10, 30*time.Second)
	}
	// 无误报证据上链：无人被罚没/除名
	for _, n := range nodes {
		n.mu.Lock()
		slashed := n.state.TotalSlashedUMK
		n.mu.Unlock()
		if slashed != 0 {
			t.Fatalf("honest validators slashed during stall recovery: %d umk", slashed)
		}
	}
}

// 旧链数据兼容：v2 签名（不绑 round）的已确认区块与投票，
// 节点重启重放必须能加载（codespace 停在 754 的链靠此恢复）；
// 但 v2 签名拼不出双签证据。
func TestLegacyV2ChainReplay(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	dir := t.TempDir()
	s := GenesisState(g)
	for h := int64(1); h <= 3; h++ {
		set := s.ValidatorSetFor(h)
		proposer := ProposerForSet(set, h, 0)
		b := &Block{ChainID: g.ChainID, Height: h, Round: 0, PrevHash: s.LastHash,
			Timestamp: 1766793600 + h*2, Proposer: proposer.Address,
			RewardUMK: keeper.BlockReward(h)}
		if h > 1 {
			for _, v := range set {
				b.PrevVoters = append(b.PrevVoters, v.Address)
			}
		}
		b.Hash = b.ComputeHash()
		ed, ml, err := keys[proposer.Address].SignHybrid(b.legacySignBytes())
		if err != nil {
			t.Fatal(err)
		}
		b.ProposerSig, b.ProposerMLDSASig = ed, ml
		if err := s.ValidateAndApplyBlock(b); err != nil {
			t.Fatalf("legacy block %d rejected: %v", h, err)
		}
		var votes []*Vote
		for _, v := range set[:3] {
			vote := &Vote{ChainID: g.ChainID, Height: h, BlockHash: b.Hash, Voter: v.Address,
				PubKeyHex: v.PubKeyHex, MLDSAPubKeyHex: v.MLDSAPubHex}
			ed, ml, err := keys[v.Address].SignHybrid(vote.legacySignBytes())
			if err != nil {
				t.Fatal(err)
			}
			vote.SigHex, vote.MLDSASigHex = ed, ml
			votes = append(votes, vote)
		}
		if err := AppendBlock(dir, &CommittedBlock{Block: b, Votes: votes}, s); err != nil {
			t.Fatal(err)
		}
	}
	n, err := NewNode(Config{Genesis: g, Key: valKeys[0], DataDir: dir,
		Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatalf("legacy chain replay failed: %v", err)
	}
	if n.Height() != 3 {
		t.Fatalf("replayed height=%d, want 3", n.Height())
	}
}
