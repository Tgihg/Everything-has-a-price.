package node

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/keeper"
)

// buildChainBlocks 构造 n 个全员投票的已确认空块并应用到状态，返回区块与终态
func buildChainBlocks(t *testing.T, g *Genesis, valKeys []*KeyFile, n int) ([]*CommittedBlock, *State) {
	t.Helper()
	state := GenesisState(g)
	byAddr := map[string]*KeyFile{}
	var allVoters []string
	for _, k := range valKeys {
		byAddr[k.Address] = k
		allVoters = append(allVoters, k.Address)
	}
	sort.Strings(allVoters)
	var blocks []*CommittedBlock
	for h := int64(1); h <= int64(n); h++ {
		set := state.ValidatorSetFor(h)
		proposer := ProposerForSet(set, h, 0)
		var prevVoters []string
		if h > 1 {
			prevVoters = allVoters
		}
		b := &Block{
			ChainID: g.ChainID, Height: h, Round: 0, PrevHash: state.LastHash,
			Timestamp: 1767000000 + h*2, Proposer: proposer.Address,
			RewardUMK: keeper.BlockReward(h), PrevVoters: prevVoters,
		}
		b.Hash = b.ComputeHash()
		ed, ml, err := byAddr[proposer.Address].SignHybrid(b.SignBytes())
		if err != nil {
			t.Fatal(err)
		}
		b.ProposerSig, b.ProposerMLDSASig = ed, ml
		var votes []*Vote
		for _, k := range valKeys {
			v := &Vote{ChainID: g.ChainID, Height: h, Round: 0, BlockHash: b.Hash, Voter: k.Address, PubKeyHex: k.PubKeyHex, MLDSAPubKeyHex: k.MLDSAPubHex}
			ed, ml, err := k.SignHybrid(v.SignBytes())
			if err != nil {
				t.Fatal(err)
			}
			v.SigHex, v.MLDSASigHex = ed, ml
			votes = append(votes, v)
		}
		if err := ValidateVotes(g.ChainID, set, b, votes); err != nil {
			t.Fatal(err)
		}
		if err := state.ValidateAndApplyBlock(b); err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, &CommittedBlock{Block: b, Votes: votes})
	}
	return blocks, state
}

// writeBlocksFile 以指定格式把区块写入数据目录（old=旧格式原样 JSON）
func writeBlocksFile(t *testing.T, dir string, blocks []*CommittedBlock, state *State, old bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, cb := range blocks {
		var raw []byte
		var err error
		if old {
			raw, err = json.Marshal(cb)
		} else {
			raw, err = encodeStoredBlock(cb)
		}
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(raw)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(blocksPath(dir), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = state
}

func readStoredLines(t *testing.T, dir string) []string {
	t.Helper()
	f, err := os.Open(blocksPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if len(sc.Bytes()) > 0 {
			lines = append(lines, string(sc.Bytes()))
		}
	}
	return lines
}

// TestStorageBlockSizes 量旧格式 / v2 紧凑 / 修剪后单块字节数（4 与 5 验证者全员投票）
func TestStorageBlockSizes(t *testing.T) {
	for _, nVal := range []int{4, 5} {
		g, valKeys, _ := testGenesis(t, nVal)
		blocks, _ := buildChainBlocks(t, g, valKeys, 2)
		cb := blocks[1] // 高度 2，带 prev_voters
		oldRaw, _ := json.Marshal(cb)
		v2Raw, err := encodeStoredBlock(cb)
		if err != nil {
			t.Fatal(err)
		}
		prunedCB := &CommittedBlock{Block: &Block{}}
		*prunedCB.Block = *cb.Block
		stripForPrune(prunedCB)
		prunedRaw, err := encodeStoredBlock(prunedCB)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("validators=%d old=%dB v2=%dB pruned=%dB | old %.2fGB/day v2 %.2fGB/day pruned %.1fMB/day (43200 blocks/day, empty txs)",
			nVal, len(oldRaw)+1, len(v2Raw)+1, len(prunedRaw)+1,
			float64(len(oldRaw)+1)*43200/1e9, float64(len(v2Raw)+1)*43200/1e9, float64(len(prunedRaw)+1)*43200/1e6)
		if len(v2Raw) >= len(oldRaw)*3/5 {
			t.Errorf("v2 %dB not <60%% of old %dB", len(v2Raw), len(oldRaw))
		}
		if len(prunedRaw) > 1000 {
			t.Errorf("pruned block %dB, want <1000B", len(prunedRaw))
		}
	}
}

// TestOldFormatCompatAndPruneMigration 旧格式可读；修剪时迁移 v2 并剥离旧块；重放状态一致
func TestOldFormatCompatAndPruneMigration(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	blocks, state := buildChainBlocks(t, g, valKeys, 6)
	dir := t.TempDir()
	writeBlocksFile(t, dir, blocks, state, true)

	loaded, loadedBlocks, err := LoadChain(g, dir)
	if err != nil {
		t.Fatalf("load old format: %v", err)
	}
	if loaded.Height != 6 || loaded.LastHash != state.LastHash {
		t.Fatalf("old format replay height=%d hash=%s want 6/%s", loaded.Height, loaded.LastHash, state.LastHash)
	}
	if len(loadedBlocks[5].Votes) != 4 {
		t.Fatalf("old format votes=%d want 4", len(loadedBlocks[5].Votes))
	}

	newly, err := PruneChainFile(dir, 2, 6)
	if err != nil {
		t.Fatal(err)
	}
	if newly != 4 {
		t.Fatalf("newly pruned=%d want 4", newly)
	}
	lines := readStoredLines(t, dir)
	if len(lines) != 6 {
		t.Fatalf("lines=%d want 6", len(lines))
	}
	for i, line := range lines {
		var probe struct {
			V      int  `json:"v"`
			Pruned bool `json:"pruned"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Fatal(err)
		}
		if probe.V != 2 {
			t.Errorf("line %d version=%d want 2 (migrated)", i, probe.V)
		}
		wantPruned := i < 4
		if probe.Pruned != wantPruned {
			t.Errorf("line %d pruned=%v want %v", i, probe.Pruned, wantPruned)
		}
	}

	reloaded, reloadedBlocks, err := LoadChain(g, dir)
	if err != nil {
		t.Fatalf("reload after prune: %v", err)
	}
	if reloaded.Height != 6 || reloaded.LastHash != state.LastHash || reloaded.TotalIssuedUMK != state.TotalIssuedUMK {
		t.Fatalf("pruned replay mismatch height=%d hash=%s issued=%d", reloaded.Height, reloaded.LastHash, reloaded.TotalIssuedUMK)
	}
	if got := EarliestFullHeight(reloadedBlocks); got != 5 {
		t.Fatalf("earliest full=%d want 5", got)
	}
	if len(reloadedBlocks[4].Votes) != 4 || reloadedBlocks[4].Votes[0].MLDSAPubKeyHex == "" {
		t.Fatal("full block votes/pubkeys not restored from v2")
	}
	if !reloadedBlocks[0].Block.Pruned || len(reloadedBlocks[0].Votes) != 0 || reloadedBlocks[0].Block.ProposerSig != "" {
		t.Fatal("pruned block still carries votes/signatures")
	}
	// prev_voters 与交易保留（离线记账/状态重放依据）
	if len(reloadedBlocks[3].Block.PrevVoters) != 4 {
		t.Fatal("pruned block lost prev_voters")
	}
}

// TestPruneBoundaryEvidenceWindow 修剪边界：cutoff 块被剥离，cutoff+1 块投票完整、
// 仍可构造有效双签证据；窗口外投票不可恢复（须靠归档节点）。
func TestPruneBoundaryEvidenceWindow(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	blocks, state := buildChainBlocks(t, g, valKeys, 10)
	dir := t.TempDir()
	writeBlocksFile(t, dir, blocks, state, false)
	// keep=3, tip=10 => cutoff=7
	if _, err := PruneChainFile(dir, 3, 10); err != nil {
		t.Fatal(err)
	}
	_, loaded, err := LoadChain(g, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded[6].Block.Pruned {
		t.Fatal("height 7 (cutoff) should be pruned")
	}
	if loaded[7].Block.Pruned || len(loaded[7].Votes) != 4 {
		t.Fatal("height 8 (cutoff+1) should keep full votes")
	}
	// 用高度 8 保留的投票 + 同轮次冲突投票构造证据，应验签通过
	voteA := loaded[7].Votes[0]
	var voterKey *KeyFile
	for _, k := range valKeys {
		if k.Address == voteA.Voter {
			voterKey = k
		}
	}
	conflictHash := strings.Repeat("b", 64)
	voteB := &Vote{ChainID: g.ChainID, Height: 8, Round: 0, BlockHash: conflictHash, Voter: voterKey.Address, PubKeyHex: voterKey.PubKeyHex, MLDSAPubKeyHex: voterKey.MLDSAPubHex}
	ed, ml, err := voterKey.SignHybrid(voteB.SignBytes())
	if err != nil {
		t.Fatal(err)
	}
	voteB.SigHex, voteB.MLDSASigHex = ed, ml
	round := int64(0)
	ev := &DoubleSignEvidence{
		ChainID: g.ChainID, Kind: "vote", Validator: voteA.Voter, Height: 8, Round: &round,
		HashA: voteA.BlockHash, HashB: conflictHash,
		PubKeyHex: voteA.PubKeyHex, MLDSAPubKeyHex: voteA.MLDSAPubKeyHex,
		SigAHex: voteA.SigHex, MLDSASigAHex: voteA.MLDSASigHex,
		SigBHex: voteB.SigHex, MLDSASigBHex: voteB.MLDSASigHex,
	}
	if err := ev.Verify(); err != nil {
		t.Fatalf("evidence from retained votes should verify: %v", err)
	}
}

// TestPrunedReplayRejectsTamper 篡改修剪区块字段（奖励/哈希链）重放必须报错
func TestPrunedReplayRejectsTamper(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	blocks, state := buildChainBlocks(t, g, valKeys, 6)
	dir := t.TempDir()
	writeBlocksFile(t, dir, blocks, state, false)
	if _, err := PruneChainFile(dir, 2, 6); err != nil {
		t.Fatal(err)
	}
	lines := readStoredLines(t, dir)
	// 篡改第 2 块（已修剪）的 reward_umk
	var sb storedBlock
	if err := json.Unmarshal([]byte(lines[1]), &sb); err != nil {
		t.Fatal(err)
	}
	sb.Block.RewardUMK++
	raw, _ := json.Marshal(&sb)
	lines[1] = string(raw)
	if err := os.WriteFile(blocksPath(dir), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadChain(g, dir); err == nil {
		t.Fatal("tampered pruned block should fail replay")
	} else {
		t.Logf("tamper rejected as expected: %v", err)
	}
}

// TestArchiveModeNoPrune 归档模式（keep=0）不改文件
func TestArchiveModeNoPrune(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	blocks, state := buildChainBlocks(t, g, valKeys, 4)
	dir := t.TempDir()
	writeBlocksFile(t, dir, blocks, state, true)
	before, _ := os.ReadFile(blocksPath(dir))
	newly, err := PruneChainFile(dir, 0, 4)
	if err != nil || newly != 0 {
		t.Fatalf("archive prune newly=%d err=%v", newly, err)
	}
	after, _ := os.ReadFile(blocksPath(dir))
	if string(before) != string(after) {
		t.Fatal("archive mode modified blocks file")
	}
}

// TestServeSyncRefusesPrunedRange 同步请求落入修剪区：明确 sync_error，不发残缺区块
func TestServeSyncRefusesPrunedRange(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	blocks, state := buildChainBlocks(t, g, valKeys, 6)
	dir := t.TempDir()
	writeBlocksFile(t, dir, blocks, state, false)
	if _, err := PruneChainFile(dir, 2, 6); err != nil {
		t.Fatal(err)
	}
	n, err := NewNode(Config{
		Genesis: g, Key: valKeys[0], Listen: "127.0.0.1:0",
		DataDir: dir, PruneKeepBlocks: 2, Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	p := &peerConn{conn: server, id: "peer1"}
	go n.serveSync(p, 1)
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read sync_error: %v", err)
	}
	var env msgEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		t.Fatal(err)
	}
	if env.Type != "sync_error" {
		t.Fatalf("envelope type=%q want sync_error", env.Type)
	}
	var se syncErrorMsg
	if err := json.Unmarshal(env.Payload, &se); err != nil {
		t.Fatal(err)
	}
	if se.EarliestFullHeight != 5 || !strings.Contains(se.Reason, "archive") {
		t.Fatalf("sync_error=%+v want earliest=5 archive reason", se)
	}
}

// TestTryCommitRejectsStrippedBlock 收到剥离签名的残缺区块必须拒绝确认
func TestTryCommitRejectsStrippedBlock(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	blocks, _ := buildChainBlocks(t, g, valKeys, 1)
	n, err := NewNode(Config{
		Genesis: g, Key: valKeys[0], Listen: "127.0.0.1:0",
		DataDir: t.TempDir(), Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	stripped := &CommittedBlock{Block: &Block{}}
	*stripped.Block = *blocks[0].Block
	stripForPrune(stripped)
	stripped.Block.Pruned = false // 模拟网络传输后标记丢失、只剩残缺数据
	if n.tryCommit(stripped, nil) {
		t.Fatal("stripped block should be rejected")
	}
	if n.Height() != 0 {
		t.Fatalf("height=%d want 0 after rejection", n.Height())
	}
	// 完整区块可正常确认
	if !n.tryCommit(blocks[0], nil) {
		t.Fatal("full block should commit")
	}
}

// TestPrunedNetworkSyncAndRestart 集成：4 节点中 3 个修剪、1 个归档；
// 修剪节点重启恢复并追上；新节点只连修剪节点时同步被拒、连归档节点后追上。
func TestPrunedNetworkSyncAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	g, valKeys, _ := testGenesis(t, 4)
	base := t.TempDir()
	ports := []int{36801, 36802, 36803, 36804, 36805}
	addr := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", ports[i]) }
	peersOf := func(i int) []string {
		var ps []string
		for j := 0; j < 4; j++ {
			if j != i {
				ps = append(ps, addr(j))
			}
		}
		return ps
	}
	startVal := func(i int) *Node {
		keep := int64(5) // val1-3 修剪
		if i == 3 {
			keep = 0 // val4 归档
		}
		n, err := NewNode(Config{
			Genesis: g, Key: valKeys[i], Listen: addr(i), Peers: peersOf(i),
			DataDir:         filepath.Join(base, fmt.Sprintf("val%d", i+1)),
			BlockTime:       200 * time.Millisecond,
			PruneKeepBlocks: keep,
			Logger:          log.New(io.Discard, "", 0),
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
		nodes[i] = startVal(i)
	}
	defer func() {
		for _, n := range nodes {
			if n != nil {
				n.Stop()
			}
		}
	}()
	for _, n := range nodes {
		waitHeight(t, n, 30, 30*time.Second)
	}
	// 修剪节点应已剥离旧块（异步修剪或内存标记）
	deadline := time.Now().Add(10 * time.Second)
	for {
		nodes[0].mu.Lock()
		earliest := EarliestFullHeight(nodes[0].blocks)
		nodes[0].mu.Unlock()
		if earliest > 10 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pruned node earliest full=%d, want >10", earliest)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 重启修剪节点 val1：从修剪后数据目录重放恢复并追上
	nodes[0].Stop()
	stoppedAt := nodes[0].Height()
	nodes[0] = startVal(0)
	waitHeight(t, nodes[0], stoppedAt+3, 20*time.Second)

	// 新节点只连修剪节点 val1：同步应被明确拒绝，高度停在 0
	freshKey, _ := GenerateKey("fresh")
	freshDir := filepath.Join(base, "fresh")
	startFresh := func(peers []string) *Node {
		n, err := NewNode(Config{
			Genesis: g, Key: freshKey, Listen: addr(4), Peers: peers,
			DataDir: freshDir, BlockTime: 200 * time.Millisecond,
			Logger: log.New(io.Discard, "", 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Start(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	fresh := startFresh([]string{addr(0)})
	time.Sleep(3 * time.Second)
	if h := fresh.Height(); h != 0 {
		t.Fatalf("fresh node synced to %d from pruned node, want refusal (0)", h)
	}
	fresh.Stop()
	time.Sleep(300 * time.Millisecond)
	// 改连归档节点 val4：完整同步追上
	fresh = startFresh([]string{addr(3)})
	defer fresh.Stop()
	waitHeight(t, fresh, 20, 30*time.Second)
}
