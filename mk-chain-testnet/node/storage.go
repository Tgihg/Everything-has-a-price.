package node

// ---------- 磁盘存储格式 v2（磁盘瘦身，2026-12-29） ----------
//
// 背景：旧格式把 CommittedBlock 原样 JSON 落盘，每票重复存投票者的
// Ed25519+ML-DSA 公钥（hex 共 2688 字符）与两份签名（hex 共 4968 字符），
// 5 验证者全员投票时实测 45,182 B/块，2 秒出块约 1.95 GB/天。
//
// v2 紧凑格式（仅落盘，P2P 传输格式不变，旧节点仍可与新节点互相同步）：
//   - 投票只存 {voter, round, sig_b64, mldsa_sig_b64}：公钥由该高度
//     验证者集查表恢复，height/block_hash/chain_id 由所在区块推导，
//     签名由 hex 改 base64（2420 B 的 ML-DSA 签名 4840 -> 3232 字符）。
//   - 提议者签名同样改 base64。
//   - 修剪过的区块（pruned=true）剥离全部投票与提议者签名，只保留
//     哈希链字段、prev_voters 与交易；本地重放时校验哈希链、提议者
//     轮转、奖励与交易签名，不校验已剥离的签名（见 LoadChain 说明）。
//
// 向后兼容：LoadChain 逐行识别格式——无 "v" 字段为旧格式（原样解析），
// "v":2 为新格式。旧数据目录可直接用新代码启动，新区块以 v2 追加；
// 修剪重写时旧格式行会被一并转成 v2（修剪区为 pruned 形态）。

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultPruneKeepBlocks CLI 默认保留完整签名数据的最近区块数。
// 理由：双签证据须在作恶者质押/解绑期（主网 unbonding 302,400 块=7 天）
// 内提交才罚得到；但证据由「观察到冲突签名的任何人」持有即可提交，
// 本地节点保留投票只是为了自己能构造证据。节点内存双签检测历史只留
// 最近 10,000 块，默认窗口 100,000 块（约 2.3 天）是其 10 倍，给运维
// 留足从本机提取证据的时间；更早的证据依赖归档节点（--prune-keep-blocks 0）
// 或当时观察到冲突签名的节点。窗口内完整数据约 2.1 GB（5 验证者），
// Altare 免费 15 GB 可承受；Railway 0.5 GB 卷须调小（部署文档建议 5,000）。
const DefaultPruneKeepBlocks int64 = 100_000

// storedVote v2 落盘投票：公钥/高度/哈希/链ID 均可推导，不重复存
type storedVote struct {
	Voter       string `json:"voter"`
	Round       int64  `json:"round,omitempty"`
	SigB64      string `json:"sig_b64"`
	MLDSASigB64 string `json:"mldsa_sig_b64"`
}

// storedBlockBody v2 落盘区块体：与 Block 同字段，提议者签名改 base64，
// 修剪后两签名为空并省略
type storedBlockBody struct {
	ChainID             string   `json:"chain_id,omitempty"`
	Height              int64    `json:"height"`
	Round               int64    `json:"round"`
	PrevHash            string   `json:"prev_hash"`
	Timestamp           int64    `json:"timestamp_unix"`
	Proposer            string   `json:"proposer"`
	RewardUMK           int64    `json:"reward_umk"`
	PrevVoters          []string `json:"prev_voters,omitempty"`
	Txs                 []*Tx    `json:"txs"`
	Hash                string   `json:"hash"`
	ProposerSigB64      string   `json:"proposer_sig_b64,omitempty"`
	ProposerMLDSASigB64 string   `json:"proposer_mldsa_sig_b64,omitempty"`
}

// storedBlock v2 落盘一行
type storedBlock struct {
	V      int              `json:"v"`
	Pruned bool             `json:"pruned,omitempty"`
	Block  *storedBlockBody `json:"block"`
	Votes  []storedVote     `json:"votes,omitempty"`
}

func hexToB64(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func b64ToHex(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// encodeStoredBlock 把已确认区块编码为 v2 落盘行（不含换行）。
// cb.Block.Pruned 为 true 时只写修剪形态（无投票、无提议者签名）。
func encodeStoredBlock(cb *CommittedBlock) ([]byte, error) {
	b := cb.Block
	body := &storedBlockBody{
		ChainID: b.ChainID, Height: b.Height, Round: b.Round,
		PrevHash: b.PrevHash, Timestamp: b.Timestamp, Proposer: b.Proposer,
		RewardUMK: b.RewardUMK, PrevVoters: b.PrevVoters, Txs: b.Txs, Hash: b.Hash,
	}
	sb := &storedBlock{V: 2, Pruned: b.Pruned, Block: body}
	if !b.Pruned {
		var err error
		if body.ProposerSigB64, err = hexToB64(b.ProposerSig); err != nil {
			return nil, fmt.Errorf("encode proposer sig: %w", err)
		}
		if body.ProposerMLDSASigB64, err = hexToB64(b.ProposerMLDSASig); err != nil {
			return nil, fmt.Errorf("encode proposer mldsa sig: %w", err)
		}
		for _, v := range cb.Votes {
			sv := storedVote{Voter: v.Voter, Round: v.Round}
			if sv.SigB64, err = hexToB64(v.SigHex); err != nil {
				return nil, fmt.Errorf("encode vote sig: %w", err)
			}
			if sv.MLDSASigB64, err = hexToB64(v.MLDSASigHex); err != nil {
				return nil, fmt.Errorf("encode vote mldsa sig: %w", err)
			}
			sb.Votes = append(sb.Votes, sv)
		}
	}
	return json.Marshal(sb)
}

// decodeStoredLine 解析 blocks.jsonl 一行（旧格式或 v2），恢复为内存形态。
// setFor 返回某高度生效的验证者集，用于给 v2 投票补回公钥；
// 投票者不在集内视为数据损坏并报错（不静默跳过）。
func decodeStoredLine(line []byte, setFor func(height int64) []GenesisValidator) (*CommittedBlock, error) {
	var probe struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(line, &probe); err != nil {
		return nil, err
	}
	if probe.V == 0 {
		// 旧格式：CommittedBlock 原样 JSON
		var cb CommittedBlock
		if err := json.Unmarshal(line, &cb); err != nil {
			return nil, err
		}
		if cb.Block == nil {
			return nil, errors.New("stored line missing block")
		}
		return &cb, nil
	}
	if probe.V != 2 {
		return nil, fmt.Errorf("unknown blocks.jsonl storage version %d (upgrade mapkd)", probe.V)
	}
	var sb storedBlock
	if err := json.Unmarshal(line, &sb); err != nil {
		return nil, err
	}
	if sb.Block == nil {
		return nil, errors.New("stored line missing block")
	}
	body := sb.Block
	b := &Block{
		ChainID: body.ChainID, Height: body.Height, Round: body.Round,
		PrevHash: body.PrevHash, Timestamp: body.Timestamp, Proposer: body.Proposer,
		RewardUMK: body.RewardUMK, PrevVoters: body.PrevVoters, Txs: body.Txs,
		Hash: body.Hash, Pruned: sb.Pruned,
	}
	if sb.Pruned {
		if len(sb.Votes) > 0 || body.ProposerSigB64 != "" || body.ProposerMLDSASigB64 != "" {
			return nil, fmt.Errorf("pruned block %d still carries signatures", b.Height)
		}
		return &CommittedBlock{Block: b}, nil
	}
	var err error
	if b.ProposerSig, err = b64ToHex(body.ProposerSigB64); err != nil {
		return nil, fmt.Errorf("decode proposer sig: %w", err)
	}
	if b.ProposerMLDSASig, err = b64ToHex(body.ProposerMLDSASigB64); err != nil {
		return nil, fmt.Errorf("decode proposer mldsa sig: %w", err)
	}
	set := setFor(b.Height)
	byAddr := make(map[string]GenesisValidator, len(set))
	for _, v := range set {
		byAddr[v.Address] = v
	}
	cb := &CommittedBlock{Block: b}
	for _, sv := range sb.Votes {
		entry, ok := byAddr[sv.Voter]
		if !ok {
			return nil, fmt.Errorf("stored vote voter %s not in validator set for height %d", sv.Voter, b.Height)
		}
		v := &Vote{
			ChainID: b.ChainID, Height: b.Height, Round: sv.Round, BlockHash: b.Hash,
			Voter: sv.Voter, PubKeyHex: entry.PubKeyHex, MLDSAPubKeyHex: entry.MLDSAPubHex,
		}
		if v.SigHex, err = b64ToHex(sv.SigB64); err != nil {
			return nil, fmt.Errorf("decode vote sig: %w", err)
		}
		if v.MLDSASigHex, err = b64ToHex(sv.MLDSASigB64); err != nil {
			return nil, fmt.Errorf("decode vote mldsa sig: %w", err)
		}
		cb.Votes = append(cb.Votes, v)
	}
	return cb, nil
}

// stripForPrune 就地剥离区块的投票与提议者签名并标记 Pruned。
// 注意：propHist 等持有同一 *Block 的引用会看到签名被剥离——这正是
// 修剪窗口的语义：窗口外不再能由本机数据构造提议双签证据。
func stripForPrune(cb *CommittedBlock) {
	cb.Votes = nil
	cb.Block.ProposerSig = ""
	cb.Block.ProposerMLDSASig = ""
	cb.Block.Pruned = true
}

// EarliestFullHeight 返回内存区块中第一个未修剪高度；全部已修剪时
// 返回 tip+1，无区块时返回 1。同步服务据此拒绝修剪区请求。
func EarliestFullHeight(blocks []*CommittedBlock) int64 {
	for _, cb := range blocks {
		if !cb.Block.Pruned {
			return cb.Block.Height
		}
	}
	if len(blocks) > 0 {
		return blocks[len(blocks)-1].Block.Height + 1
	}
	return 1
}

// pruneCutoff 修剪截止高度（含）：height <= cutoff 的区块可修剪。
// keep<=0 表示归档模式，永不修剪，返回 0。
func pruneCutoff(tipHeight, keepBlocks int64) int64 {
	if keepBlocks <= 0 {
		return 0
	}
	return tipHeight - keepBlocks
}

// PruneChainFile 同步修剪 blocks.jsonl：把 height <= tip-keep 的区块
// 重写为修剪形态，其余行转成 v2 紧凑形态（旧格式一并迁移）。
// 原子性：写临时文件 + fsync + rename + 目录 fsync，崩溃时原文件完好。
// 调用方须保证无并发 AppendBlock（启动时用）；运行中修剪走 node.go
// 的异步两阶段路径（preparePrunedTemp + finalizePrunedTemp）。
// keep<=0（归档）或无可修剪区块时不改文件，返回 0。
func PruneChainFile(dataDir string, keepBlocks, tipHeight int64) (int, error) {
	cutoff := pruneCutoff(tipHeight, keepBlocks)
	if cutoff <= 0 {
		return 0, nil
	}
	tmpPath, newly, err := preparePrunedTemp(dataDir, cutoff, tipHeight)
	if err != nil || tmpPath == "" {
		return newly, err
	}
	if err := finalizePrunedTemp(dataDir, tmpPath, nil); err != nil {
		return 0, err
	}
	return newly, nil
}

// preparePrunedTemp 修剪第一阶段（可无锁执行）：读 blocks.jsonl 中
// height <= snapshotTip 的行（按高度有序，读到 snapshotTip 即停，
// 不会读到并发追加的半行），转换后写入临时文件并 fsync。
//   - height <= cutoff：转修剪形态
//   - cutoff < height <= snapshotTip：v2 行原样保留，旧格式行转 v2
//
// 无变化时返回 tmpPath=""。临时文件残留（崩溃）不影响原文件，
// 下次修剪会覆盖，LoadChain 也不读它。
func preparePrunedTemp(dataDir string, cutoff, snapshotTip int64) (string, int, error) {
	path := blocksPath(dataDir)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	type rawLine struct {
		height int64
		pruned bool
		v      int
		line   []byte
	}
	var lines []rawLine
	changed := false
	newlyPruned := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := append([]byte{}, sc.Bytes()...)
		if len(line) == 0 {
			continue
		}
		var probe struct {
			V      int  `json:"v"`
			Pruned bool `json:"pruned"`
			Block  struct {
				Height int64 `json:"height"`
			} `json:"block"`
		}
		if err := json.Unmarshal(line, &probe); err != nil {
			f.Close()
			return "", 0, fmt.Errorf("corrupt blocks.jsonl during prune: %w", err)
		}
		if probe.Block.Height > snapshotTip {
			break // 快照之后的行由 finalize 阶段从内存补写
		}
		lines = append(lines, rawLine{height: probe.Block.Height, pruned: probe.Pruned, v: probe.V, line: line})
		if probe.V != 2 {
			changed = true // 旧格式迁移为 v2
		}
		if probe.Block.Height <= cutoff && !probe.Pruned {
			changed = true
			newlyPruned++
		}
		if probe.Block.Height == snapshotTip {
			break
		}
	}
	scanErr := sc.Err()
	f.Close()
	if scanErr != nil {
		return "", 0, scanErr
	}
	if !changed {
		return "", 0, nil
	}

	tmpPath := filepath.Join(dataDir, "blocks.jsonl.tmp")
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", 0, err
	}
	w := bufio.NewWriterSize(tmp, 1<<20)
	writeLine := func(b []byte) error {
		if _, err := w.Write(b); err != nil {
			return err
		}
		return w.WriteByte('\n')
	}
	// 转换一行：旧格式完整行自带公钥，解析不依赖验证者集；
	// v2 完整行原样保留；修剪区行剥离投票，无需恢复公钥。
	noSet := func(int64) []GenesisValidator { return nil }
	for _, rl := range lines {
		if rl.height > cutoff && !rl.pruned && rl.v == 2 {
			if err := writeLine(rl.line); err != nil {
				tmp.Close()
				return "", 0, err
			}
			continue
		}
		cb, err := decodeStoredLine(rl.line, noSet)
		if err != nil {
			cb, err = decodeForPrune(rl.line)
			if err != nil {
				tmp.Close()
				return "", 0, err
			}
		}
		if rl.height <= cutoff {
			stripForPrune(cb)
		}
		enc, err := encodeStoredBlock(cb)
		if err != nil {
			tmp.Close()
			return "", 0, err
		}
		if err := writeLine(enc); err != nil {
			tmp.Close()
			return "", 0, err
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return "", 0, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	return tmpPath, newlyPruned, nil
}

// finalizePrunedTemp 修剪第二阶段：把 extra（快照之后新确认的区块，
// 内存形态）追加进临时文件，fsync 后原子 rename 覆盖 blocks.jsonl。
// 运行中调用时调用方须持节点锁，保证与 AppendBlock 互斥——否则
// rename 会丢掉并发追加的行。extra 为空时仅 rename。
func finalizePrunedTemp(dataDir, tmpPath string, extra []*CommittedBlock) error {
	if len(extra) > 0 {
		tmp, err := os.OpenFile(tmpPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		w := bufio.NewWriterSize(tmp, 1<<20)
		for _, cb := range extra {
			enc, err := encodeStoredBlock(cb)
			if err != nil {
				tmp.Close()
				return err
			}
			if _, err := w.Write(append(enc, '\n')); err != nil {
				tmp.Close()
				return err
			}
		}
		if err := w.Flush(); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, blocksPath(dataDir)); err != nil {
		return err
	}
	if dir, err := os.Open(dataDir); err == nil {
		dir.Sync()
		dir.Close()
	}
	return nil
}

// decodeForPrune 解析一行只取区块体（不恢复投票公钥），供修剪重写用：
// 修剪后投票被剥离，无需验证者集。
func decodeForPrune(line []byte) (*CommittedBlock, error) {
	var probe struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(line, &probe); err != nil {
		return nil, err
	}
	if probe.V == 0 {
		var cb CommittedBlock
		if err := json.Unmarshal(line, &cb); err != nil {
			return nil, err
		}
		if cb.Block == nil {
			return nil, errors.New("stored line missing block")
		}
		return &cb, nil
	}
	if probe.V != 2 {
		return nil, fmt.Errorf("unknown blocks.jsonl storage version %d (upgrade mapkd)", probe.V)
	}
	var sb storedBlock
	if err := json.Unmarshal(line, &sb); err != nil {
		return nil, err
	}
	if sb.Block == nil {
		return nil, errors.New("stored line missing block")
	}
	body := sb.Block
	b := &Block{
		ChainID: body.ChainID, Height: body.Height, Round: body.Round,
		PrevHash: body.PrevHash, Timestamp: body.Timestamp, Proposer: body.Proposer,
		RewardUMK: body.RewardUMK, PrevVoters: body.PrevVoters, Txs: body.Txs,
		Hash: body.Hash, Pruned: sb.Pruned,
	}
	var err error
	if b.ProposerSig, err = b64ToHex(body.ProposerSigB64); err != nil {
		return nil, err
	}
	if b.ProposerMLDSASig, err = b64ToHex(body.ProposerMLDSASigB64); err != nil {
		return nil, err
	}
	// 投票不恢复：修剪重写中完整区 v2 行原样保留，不会走到这里；
	// 修剪区投票将被剥离。返回空投票即可。
	return &CommittedBlock{Block: b}, nil
}
