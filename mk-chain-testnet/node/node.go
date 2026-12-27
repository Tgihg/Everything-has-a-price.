package node

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/mapk/mapk-chain/x/mk/keeper"
)

type Config struct {
	Genesis   *Genesis
	Key       *KeyFile // 本节点身份；若地址在验证者集中则参与出块投票
	Listen    string   // P2P 监听地址，如 0.0.0.0:26656
	Peers     []string // 对端 P2P 地址列表
	DataDir   string
	APIAddr   string        // HTTP API 监听地址，可空
	BlockTime time.Duration // 出块间隔，默认 2 秒
	Logger    *log.Logger
}

type msgEnvelope struct {
	Type    string          `json:"type"`
	From    string          `json:"from"`
	Payload json.RawMessage `json:"payload"`
}

type helloMsg struct {
	NodeID   string `json:"node_id"`
	Listen   string `json:"listen"`
	Height   int64  `json:"height"`
	LastHash string `json:"last_hash"`
}

type syncRequest struct {
	FromHeight int64 `json:"from_height"`
}

type syncResponse struct {
	Blocks []*CommittedBlock `json:"blocks"`
}

type peerConn struct {
	conn net.Conn
	mu   sync.Mutex
	id   string
}

func (p *peerConn) send(env *msgEnvelope) {
	b, err := json.Marshal(env)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	p.conn.Write(append(b, '\n'))
}

type txIndexEntry struct {
	height int64
	tx     *Tx
}

type Node struct {
	cfg    Config
	logger *log.Logger

	mu          sync.Mutex
	state       *State
	blocks      []*CommittedBlock
	mempool     map[string]*Tx
	txIndex     map[string]*txIndexEntry    // 已确认交易索引，启动时由区块重建、确认时增量更新
	proposals   map[string]*Block           // blockHash -> block（当前高度）
	votes       map[string]map[string]*Vote // blockHash -> voter -> vote
	lastVotes   map[string]*Vote            // 最新已确认区块的投票（下一块写入 prev_voters）
	voteHist    map[string]*Vote            // "height|voter" -> 首见投票（双签检测）
	propHist    map[string]*Block           // "height|proposer" -> 首见提议（双签检测）
	votedHeight int64
	votedHash   string
	round       int64
	heightStart time.Time
	proposed    map[string]bool // height/round 已提议
	seen        map[string]bool // gossip 去重
	peers       map[*peerConn]bool

	listener net.Listener
	apiSrv   *http.Server
	done     chan struct{}
	wg       sync.WaitGroup
}

func NewNode(cfg Config) (*Node, error) {
	if cfg.Genesis == nil {
		return nil, errors.New("genesis required")
	}
	if err := cfg.Genesis.Validate(); err != nil {
		return nil, err
	}
	if cfg.BlockTime <= 0 {
		cfg.BlockTime = 2 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	if _, err := cfg.Key.HybridKey(); err != nil {
		return nil, err
	}
	state, blocks, err := LoadChain(cfg.Genesis, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	n := &Node{
		cfg: cfg, logger: cfg.Logger,
		state: state, blocks: blocks, txIndex: map[string]*txIndexEntry{},
		mempool: map[string]*Tx{}, proposals: map[string]*Block{},
		votes: map[string]map[string]*Vote{}, proposed: map[string]bool{},
		lastVotes: map[string]*Vote{}, voteHist: map[string]*Vote{}, propHist: map[string]*Block{},
		seen: map[string]bool{}, peers: map[*peerConn]bool{},
		heightStart: time.Now(), done: make(chan struct{}),
	}
	for _, cb := range blocks {
		for _, tx := range cb.Block.Txs {
			n.txIndex[tx.ID()] = &txIndexEntry{height: cb.Block.Height, tx: tx}
		}
		for _, v := range cb.Votes {
			n.voteHist[fmt.Sprintf("%d|%s", v.Height, v.Voter)] = v
		}
		n.propHist[fmt.Sprintf("%d|%s", cb.Block.Height, cb.Block.Proposer)] = cb.Block
	}
	if len(blocks) > 0 {
		for _, v := range blocks[len(blocks)-1].Votes {
			n.lastVotes[v.Voter] = v
		}
	}
	return n, nil
}

func (n *Node) ID() string { return n.cfg.Key.Address }

// IsValidator 本节点是否在下一高度生效的验证者集中
func (n *Node) IsValidator() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return SetContains(n.state.ValidatorSetFor(n.state.Height+1), n.ID())
}

func (n *Node) isValidatorFor(height int64) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return SetContains(n.state.ValidatorSetFor(height), n.ID())
}

func (n *Node) Height() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.state.Height
}

func (n *Node) Balance(addr string) (int64, int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.state.Balances[addr], n.state.Nonces[addr]
}

func (n *Node) Start() error {
	ln, err := net.Listen("tcp", n.cfg.Listen)
	if err != nil {
		return err
	}
	n.listener = ln
	n.logger.Printf("节点启动 name=%s addr=%s validator=%v height=%d listen=%s peers=%v",
		n.cfg.Key.Name, n.ID(), n.IsValidator(), n.Height(), n.cfg.Listen, n.cfg.Peers)
	n.wg.Add(1)
	go n.acceptLoop()
	for _, peer := range n.cfg.Peers {
		n.wg.Add(1)
		go n.dialLoop(peer)
	}
	n.wg.Add(1)
	go n.consensusLoop()
	if n.cfg.APIAddr != "" {
		n.apiSrv = &http.Server{Addr: n.cfg.APIAddr, Handler: n.apiHandler()}
		go func() {
			if err := n.apiSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				n.logger.Printf("API 服务错误: %v", err)
			}
		}()
		n.logger.Printf("API 监听 %s", n.cfg.APIAddr)
	}
	return nil
}

func (n *Node) Stop() {
	close(n.done)
	if n.listener != nil {
		n.listener.Close()
	}
	n.mu.Lock()
	for p := range n.peers {
		p.conn.Close()
	}
	n.mu.Unlock()
	if n.apiSrv != nil {
		n.apiSrv.Close()
	}
	n.wg.Wait()
}

// ---------- P2P ----------

func (n *Node) acceptLoop() {
	defer n.wg.Done()
	for {
		conn, err := n.listener.Accept()
		if err != nil {
			return
		}
		n.registerConn(conn)
	}
}

func (n *Node) dialLoop(peer string) {
	defer n.wg.Done()
	for {
		select {
		case <-n.done:
			return
		default:
		}
		conn, err := net.DialTimeout("tcp", peer, 3*time.Second)
		if err != nil {
			select {
			case <-n.done:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		n.registerConn(conn)
		// registerConn 内部 goroutine 读消息；这里等连接断开再重连
		n.waitConnClosed(conn)
		select {
		case <-n.done:
			return
		case <-time.After(time.Second):
		}
	}
}

func (n *Node) waitConnClosed(conn net.Conn) {
	// 通过轮询 peers 集合判断该连接是否已被移除
	for {
		select {
		case <-n.done:
			return
		case <-time.After(500 * time.Millisecond):
		}
		n.mu.Lock()
		found := false
		for p := range n.peers {
			if p.conn == conn {
				found = true
				break
			}
		}
		n.mu.Unlock()
		if !found {
			return
		}
	}
}

func (n *Node) registerConn(conn net.Conn) {
	p := &peerConn{conn: conn}
	n.mu.Lock()
	n.peers[p] = true
	height, lastHash := n.state.Height, n.state.LastHash
	n.mu.Unlock()
	hello, _ := json.Marshal(helloMsg{NodeID: n.ID(), Listen: n.cfg.Listen, Height: height, LastHash: lastHash})
	p.send(&msgEnvelope{Type: "hello", From: n.ID(), Payload: hello})
	go n.readLoop(p)
}

func (n *Node) readLoop(p *peerConn) {
	defer func() {
		n.mu.Lock()
		delete(n.peers, p)
		n.mu.Unlock()
		p.conn.Close()
	}()
	reader := bufio.NewReaderSize(p.conn, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var env msgEnvelope
			if json.Unmarshal(line, &env) == nil {
				n.handleMsg(p, &env)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				select {
				case <-n.done:
				default:
				}
			}
			return
		}
	}
}

func (n *Node) broadcast(env *msgEnvelope, except *peerConn) {
	n.mu.Lock()
	peers := make([]*peerConn, 0, len(n.peers))
	for p := range n.peers {
		if p != except {
			peers = append(peers, p)
		}
	}
	n.mu.Unlock()
	for _, p := range peers {
		p.send(env)
	}
}

func (n *Node) gossipOnce(key string, env *msgEnvelope, except *peerConn) {
	n.mu.Lock()
	if n.seen[key] {
		n.mu.Unlock()
		return
	}
	n.seen[key] = true
	if len(n.seen) > 100000 {
		n.seen = map[string]bool{key: true}
	}
	n.mu.Unlock()
	n.broadcast(env, except)
}

func (n *Node) handleMsg(p *peerConn, env *msgEnvelope) {
	switch env.Type {
	case "hello":
		var h helloMsg
		if json.Unmarshal(env.Payload, &h) != nil {
			return
		}
		p.id = h.NodeID
		n.mu.Lock()
		myHeight := n.state.Height
		var toSend []*CommittedBlock
		if myHeight > h.Height {
			for _, cb := range n.blocks {
				if cb.Block.Height > h.Height && len(toSend) < 500 {
					toSend = append(toSend, cb)
				}
			}
		}
		n.mu.Unlock()
		if h.Height > myHeight {
			req, _ := json.Marshal(syncRequest{FromHeight: myHeight + 1})
			p.send(&msgEnvelope{Type: "sync_request", From: n.ID(), Payload: req})
		} else if len(toSend) > 0 {
			resp, _ := json.Marshal(syncResponse{Blocks: toSend})
			p.send(&msgEnvelope{Type: "sync_response", From: n.ID(), Payload: resp})
		}
	case "sync_request":
		var req syncRequest
		if json.Unmarshal(env.Payload, &req) != nil {
			return
		}
		n.mu.Lock()
		var toSend []*CommittedBlock
		for _, cb := range n.blocks {
			if cb.Block.Height >= req.FromHeight && len(toSend) < 500 {
				toSend = append(toSend, cb)
			}
		}
		n.mu.Unlock()
		if len(toSend) > 0 {
			resp, _ := json.Marshal(syncResponse{Blocks: toSend})
			p.send(&msgEnvelope{Type: "sync_response", From: n.ID(), Payload: resp})
		}
	case "sync_response":
		var resp syncResponse
		if json.Unmarshal(env.Payload, &resp) != nil {
			return
		}
		for _, cb := range resp.Blocks {
			n.tryCommit(cb, p)
		}
	case "proposal":
		var b Block
		if json.Unmarshal(env.Payload, &b) != nil {
			return
		}
		n.gossipOnce("proposal:"+b.Hash, env, p)
		n.onProposal(&b, p)
	case "vote":
		var v Vote
		if json.Unmarshal(env.Payload, &v) != nil {
			return
		}
		n.gossipOnce("vote:"+v.BlockHash+":"+v.Voter, env, p)
		n.onVote(&v)
	case "commit":
		var cb CommittedBlock
		if json.Unmarshal(env.Payload, &cb) != nil {
			return
		}
		n.gossipOnce("commit:"+cb.Block.Hash, env, p)
		n.tryCommit(&cb, p)
	case "tx":
		var tx Tx
		if json.Unmarshal(env.Payload, &tx) != nil {
			return
		}
		n.gossipOnce("tx:"+tx.ID(), env, p)
		n.addToMempool(&tx)
	}
}

// ---------- 共识 ----------

func (n *Node) consensusLoop() {
	defer n.wg.Done()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-n.done:
			return
		case <-ticker.C:
			n.consensusTick()
		}
	}
}

func (n *Node) consensusTick() {
	n.mu.Lock()
	height := n.state.Height + 1
	set := n.state.ValidatorSetFor(height)
	if !SetContains(set, n.ID()) {
		n.mu.Unlock()
		return
	}
	// 轮次超时：提议者掉线则换下一位验证者提议
	timeout := 2 * n.cfg.BlockTime
	if time.Since(n.heightStart) > timeout*time.Duration(n.round+1) {
		n.round++
		n.logger.Printf("高度 %d 轮次超时，进入 round %d，提议者 %s",
			height, n.round, ProposerForSet(set, height, n.round).Name)
	}
	round := n.round
	proposer := ProposerForSet(set, height, round)
	key := fmt.Sprintf("%d/%d", height, round)
	shouldPropose := proposer.Address == n.ID() && !n.proposed[key] &&
		time.Since(n.heightStart) >= n.cfg.BlockTime
	if shouldPropose {
		n.proposed[key] = true
	}
	n.mu.Unlock()
	if shouldPropose {
		n.propose(height, round)
	}
}

func (n *Node) propose(height, round int64) {
	n.mu.Lock()
	if n.state.Height+1 != height {
		n.mu.Unlock()
		return
	}
	// 从 mempool 按 nonce 顺序挑可执行交易（试算）
	trial := n.state.Clone()
	var txs []*Tx
	candidates := make([]*Tx, 0, len(n.mempool))
	for _, tx := range n.mempool {
		candidates = append(candidates, tx)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].From != candidates[j].From {
			return candidates[i].From < candidates[j].From
		}
		return candidates[i].Nonce < candidates[j].Nonce
	})
	for _, tx := range candidates {
		if len(txs) >= 500 {
			break
		}
		if err := trial.applyTx(tx, n.ID(), height); err == nil {
			txs = append(txs, tx)
		}
	}
	// 上一高度投票名单写入本块（离线记账的确定性依据，含迟到投票）
	prevVoters := []string{}
	if height > 1 {
		seen := map[string]bool{}
		for voter := range n.lastVotes {
			seen[voter] = true
		}
		if len(seen) == 0 && len(n.blocks) > 0 {
			for _, v := range n.blocks[len(n.blocks)-1].Votes {
				seen[v.Voter] = true
			}
		}
		for voter := range seen {
			prevVoters = append(prevVoters, voter)
		}
		sort.Strings(prevVoters)
		if len(prevVoters) == 0 {
			prevVoters = nil // 与 JSON 往返后的形态一致，避免各节点记账分歧
		}
	}
	b := &Block{
		ChainID: n.cfg.Genesis.ChainID,
		Height:  height, Round: round, PrevHash: n.state.LastHash,
		Timestamp: time.Now().Unix(), Proposer: n.ID(),
		RewardUMK: keeper.BlockReward(height), PrevVoters: prevVoters, Txs: txs,
	}
	b.Hash = b.ComputeHash()
	edSig, mlSig, err := n.cfg.Key.SignHybrid(b.SignBytes())
	if err != nil {
		n.mu.Unlock()
		n.logger.Printf("提议双签失败 height=%d: %v", height, err)
		return
	}
	b.ProposerSig, b.ProposerMLDSASig = edSig, mlSig
	n.mu.Unlock()

	payload, _ := json.Marshal(b)
	env := &msgEnvelope{Type: "proposal", From: n.ID(), Payload: payload}
	n.gossipOnce("proposal:"+b.Hash, env, nil)
	n.logger.Printf("提议区块 height=%d round=%d txs=%d hash=%s", height, round, len(txs), b.Hash[:12])
	n.onProposal(b, nil)
}

func (n *Node) onProposal(b *Block, from *peerConn) {
	n.recordProposalForEvidence(b)
	n.mu.Lock()
	tip := n.state.Height
	if b.Height > tip+1 {
		// 落后了，向对端请求同步
		n.mu.Unlock()
		if from != nil {
			req, _ := json.Marshal(syncRequest{FromHeight: tip + 1})
			from.send(&msgEnvelope{Type: "sync_request", From: n.ID(), Payload: req})
		}
		return
	}
	if b.Height != tip+1 {
		n.mu.Unlock()
		return
	}
	// 校验区块对当前状态可执行
	trial := n.state.Clone()
	valid := trial.ValidateAndApplyBlock(b) == nil
	if valid {
		n.proposals[b.Hash] = b
	}
	alreadyVoted := n.votedHeight == b.Height
	n.mu.Unlock()
	if !valid {
		n.logger.Printf("拒绝无效提议 height=%d proposer=%s", b.Height, b.Proposer)
		return
	}
	if !n.isValidatorFor(b.Height) || alreadyVoted {
		return
	}
	// 投票并广播
	v := &Vote{ChainID: n.cfg.Genesis.ChainID, Height: b.Height, BlockHash: b.Hash, Voter: n.ID(), PubKeyHex: n.cfg.Key.PubKeyHex, MLDSAPubKeyHex: n.cfg.Key.MLDSAPubHex}
	edSig, mlSig, err := n.cfg.Key.SignHybrid(v.SignBytes())
	if err != nil {
		n.logger.Printf("投票双签失败 height=%d: %v", b.Height, err)
		return
	}
	v.SigHex, v.MLDSASigHex = edSig, mlSig
	n.mu.Lock()
	n.votedHeight = b.Height
	n.votedHash = b.Hash
	n.mu.Unlock()
	payload, _ := json.Marshal(v)
	n.gossipOnce("vote:"+v.BlockHash+":"+v.Voter,
		&msgEnvelope{Type: "vote", From: n.ID(), Payload: payload}, nil)
	n.onVote(v)
}

// ---------- 双签检测与证据自动提交 ----------

// nextNonceLocked 本节点下一笔交易的 nonce（考虑 mempool 中自己未确认的交易）
func (n *Node) nextNonceLocked() int64 {
	next := n.state.Nonces[n.ID()]
	for _, tx := range n.mempool {
		if tx.From == n.ID() && tx.Nonce >= next {
			next = tx.Nonce + 1
		}
	}
	return next
}

// submitEvidenceLocked 构造免手续费证据交易并广播（调用方持锁时先收集，锁外提交）
func (n *Node) submitEvidence(ev *DoubleSignEvidence) {
	if ev.ChainID == "" {
		ev.ChainID = n.cfg.Genesis.ChainID
	}
	if err := ev.Verify(); err != nil {
		return
	}
	n.mu.Lock()
	if n.state.SlashedEvidence[ev.ID()] {
		n.mu.Unlock()
		return
	}
	for _, tx := range n.mempool {
		if tx.Kind() == TxEvidence && tx.Evidence != nil && tx.Evidence.ID() == ev.ID() {
			n.mu.Unlock()
			return // 已有证据在 mempool
		}
	}
	nonce := n.nextNonceLocked()
	n.mu.Unlock()
	tx, err := SignTxForChain(n.cfg.Genesis.ChainID, n.cfg.Key, NewUnsignedTx(n.cfg.Key, TxEvidence, "", "", 0, 0, nonce, 0, ev))
	if err != nil {
		n.logger.Printf("构造证据交易失败: %v", err)
		return
	}
	n.logger.Printf("⚠️ 检测到双签 validator=%s height=%d kind=%s，提交证据举报（免手续费）",
		ev.Validator, ev.Height, ev.Kind)
	if err := n.SubmitTx(tx); err != nil {
		n.logger.Printf("提交证据交易失败: %v", err)
	}
}

// recordVoteForEvidence 记录投票并检测同高度冲突投票（双签）
func (n *Node) recordVoteForEvidence(v *Vote) {
	key := fmt.Sprintf("%d|%s", v.Height, v.Voter)
	n.mu.Lock()
	prev, ok := n.voteHist[key]
	if !ok {
		n.voteHist[key] = v
	}
	n.mu.Unlock()
	if ok && prev.BlockHash != v.BlockHash {
		n.submitEvidence(&DoubleSignEvidence{
			Kind: "vote", Validator: v.Voter, Height: v.Height,
			HashA: prev.BlockHash, HashB: v.BlockHash,
			PubKeyHex: v.PubKeyHex, MLDSAPubKeyHex: v.MLDSAPubKeyHex,
			SigAHex: prev.SigHex, MLDSASigAHex: prev.MLDSASigHex,
			SigBHex: v.SigHex, MLDSASigBHex: v.MLDSASigHex,
		})
	}
}

// recordProposalForEvidence 记录提议并检测同高度冲突提议（双签）
func (n *Node) recordProposalForEvidence(b *Block) {
	key := fmt.Sprintf("%d|%s", b.Height, b.Proposer)
	n.mu.Lock()
	prev, ok := n.propHist[key]
	if !ok {
		n.propHist[key] = b
	}
	// 提议者公钥取自质押记录/创世集（证据验签需要）
	var pubHex, mlPubHex string
	if st, exists := n.state.Stakes[b.Proposer]; exists {
		pubHex, mlPubHex = st.PubKeyHex, st.MLDSAPubHex
	} else {
		for _, gv := range n.cfg.Genesis.Validators {
			if gv.Address == b.Proposer {
				pubHex, mlPubHex = gv.PubKeyHex, gv.MLDSAPubHex
			}
		}
	}
	n.mu.Unlock()
	if ok && prev.Hash != b.Hash && pubHex != "" {
		n.submitEvidence(&DoubleSignEvidence{
			Kind: "proposal", Validator: b.Proposer, Height: b.Height,
			HashA: prev.Hash, HashB: b.Hash,
			PubKeyHex: pubHex, MLDSAPubKeyHex: mlPubHex,
			SigAHex: prev.ProposerSig, MLDSASigAHex: prev.ProposerMLDSASig,
			SigBHex: b.ProposerSig, MLDSASigBHex: b.ProposerMLDSASig,
		})
	}
}

func (n *Node) onVote(v *Vote) {
	n.recordVoteForEvidence(v)
	// 迟到投票：已确认区块的投票也记录，供下一块 prev_voters 名单使用
	n.mu.Lock()
	if v.Height == n.state.Height && v.BlockHash == n.state.LastHash {
		if _, ok := n.lastVotes[v.Voter]; !ok {
			n.lastVotes[v.Voter] = v
		}
	}
	if v.Height != n.state.Height+1 {
		n.mu.Unlock()
		return
	}
	set := n.state.ValidatorSetFor(v.Height)
	n.mu.Unlock()
	if err := v.Verify(set); err != nil {
		return
	}
	n.mu.Lock()
	if v.Height != n.state.Height+1 {
		n.mu.Unlock()
		return
	}
	if n.votes[v.BlockHash] == nil {
		n.votes[v.BlockHash] = map[string]*Vote{}
	}
	n.votes[v.BlockHash][v.Voter] = v
	block := n.proposals[v.BlockHash]
	voteCount := len(n.votes[v.BlockHash])
	var votes []*Vote
	for _, vote := range n.votes[v.BlockHash] {
		votes = append(votes, vote)
	}
	n.mu.Unlock()
	if block != nil && QuorumReached(voteCount, len(set)) {
		cb := &CommittedBlock{Block: block, Votes: votes}
		if n.tryCommit(cb, nil) {
			payload, _ := json.Marshal(cb)
			n.gossipOnce("commit:"+cb.Block.Hash,
				&msgEnvelope{Type: "commit", From: n.ID(), Payload: payload}, nil)
		}
	}
}

// tryCommit 校验投票与区块后落盘应用，返回是否新确认
func (n *Node) tryCommit(cb *CommittedBlock, from *peerConn) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if cb.Block.Height <= n.state.Height {
		return false
	}
	if cb.Block.Height > n.state.Height+1 {
		if from != nil {
			req, _ := json.Marshal(syncRequest{FromHeight: n.state.Height + 1})
			go from.send(&msgEnvelope{Type: "sync_request", From: n.ID(), Payload: req})
		}
		return false
	}
	set := n.state.ValidatorSetFor(cb.Block.Height)
	if err := ValidateVotes(n.cfg.Genesis.ChainID, set, cb.Block, cb.Votes); err != nil {
		n.logger.Printf("拒绝确认 height=%d: %v", cb.Block.Height, err)
		return false
	}
	if err := n.state.ValidateAndApplyBlock(cb.Block); err != nil {
		n.logger.Printf("拒绝区块 height=%d: %v", cb.Block.Height, err)
		return false
	}
	if err := AppendBlock(n.cfg.DataDir, cb, n.state); err != nil {
		n.logger.Printf("区块落盘失败 height=%d: %v", cb.Block.Height, err)
		return false
	}
	n.blocks = append(n.blocks, cb)
	for _, tx := range cb.Block.Txs {
		delete(n.mempool, tx.ID())
		n.txIndex[tx.ID()] = &txIndexEntry{height: cb.Block.Height, tx: tx}
	}
	// 记录本块投票（下一块 prev_voters 名单 + 双签检测历史）
	n.lastVotes = map[string]*Vote{}
	var evidences []*DoubleSignEvidence
	recordVote := func(v *Vote) {
		key := fmt.Sprintf("%d|%s", v.Height, v.Voter)
		if prev, ok := n.voteHist[key]; ok && prev.BlockHash != v.BlockHash {
			evidences = append(evidences, &DoubleSignEvidence{
				Kind: "vote", Validator: v.Voter, Height: v.Height,
				HashA: prev.BlockHash, HashB: v.BlockHash,
				PubKeyHex: v.PubKeyHex, MLDSAPubKeyHex: v.MLDSAPubKeyHex,
				SigAHex: prev.SigHex, MLDSASigAHex: prev.MLDSASigHex,
				SigBHex: v.SigHex, MLDSASigBHex: v.MLDSASigHex,
			})
		} else if !ok {
			n.voteHist[key] = v
		}
	}
	for _, v := range cb.Votes {
		n.lastVotes[v.Voter] = v
		recordVote(v)
	}
	for _, v := range n.votes[cb.Block.Hash] {
		if _, ok := n.lastVotes[v.Voter]; !ok {
			n.lastVotes[v.Voter] = v
		}
		recordVote(v)
	}
	if prev, ok := n.propHist[fmt.Sprintf("%d|%s", cb.Block.Height, cb.Block.Proposer)]; ok && prev.Hash != cb.Block.Hash {
		if st, exists := n.state.Stakes[cb.Block.Proposer]; exists {
			evidences = append(evidences, &DoubleSignEvidence{
				Kind: "proposal", Validator: cb.Block.Proposer, Height: cb.Block.Height,
				HashA: prev.Hash, HashB: cb.Block.Hash,
				PubKeyHex: st.PubKeyHex, MLDSAPubKeyHex: st.MLDSAPubHex,
				SigAHex: prev.ProposerSig, MLDSASigAHex: prev.ProposerMLDSASig,
				SigBHex: cb.Block.ProposerSig, MLDSASigBHex: cb.Block.ProposerMLDSASig,
			})
		}
	} else if !ok {
		n.propHist[fmt.Sprintf("%d|%s", cb.Block.Height, cb.Block.Proposer)] = cb.Block
	}
	if len(evidences) > 0 {
		go func() {
			for _, ev := range evidences {
				n.submitEvidence(ev)
			}
		}()
	}
	// 清理失效 mempool 交易（nonce 已过、证据已罚、unjail 条件消失），
	// 避免失效交易堵住同一账户后续交易的 nonce
	for id, tx := range n.mempool {
		if tx.Nonce < n.state.Nonces[tx.From] {
			delete(n.mempool, id)
			continue
		}
		switch tx.Kind() {
		case TxEvidence:
			if tx.Evidence == nil || n.state.SlashedEvidence[tx.Evidence.ID()] {
				delete(n.mempool, id)
			}
		case TxUnjail:
			if st, ok := n.state.Stakes[tx.From]; !ok || !st.Jailed {
				delete(n.mempool, id)
			}
		}
	}
	// 修剪双签检测历史（只留最近 10000 块）
	if cb.Block.Height%1000 == 0 {
		cutoff := cb.Block.Height - 10000
		for key, v := range n.voteHist {
			if v.Height < cutoff {
				delete(n.voteHist, key)
			}
		}
		for key, b := range n.propHist {
			if b.Height < cutoff {
				delete(n.propHist, key)
			}
		}
	}
	// 清理旧高度的提议/投票，重置轮次
	n.proposals = map[string]*Block{}
	n.votes = map[string]map[string]*Vote{}
	n.round = 0
	n.heightStart = time.Now()
	proposerName := n.proposerNameLocked(cb.Block.Proposer)
	n.logger.Printf("确认区块 height=%d proposer=%s txs=%d votes=%d/%d hash=%s",
		cb.Block.Height, proposerName, len(cb.Block.Txs), len(cb.Votes),
		len(set), cb.Block.Hash[:12])
	return true
}

// ---------- mempool 与交易提交 ----------

func (n *Node) addToMempool(tx *Tx) error {
	if EffectiveChainID(tx.ChainID) != EffectiveChainID(n.cfg.Genesis.ChainID) {
		return fmt.Errorf("tx chain_id %q does not match this chain %q (cross-chain replay rejected)", EffectiveChainID(tx.ChainID), EffectiveChainID(n.cfg.Genesis.ChainID))
	}
	if err := tx.VerifyBasic(); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if tx.Nonce < n.state.Nonces[tx.From] {
		return errors.New("nonce too low (already executed)")
	}
	need := tx.FeeUMK
	switch tx.Kind() {
	case TxTransfer, TxStake, TxDelegate:
		need += tx.AmountUMK
	}
	// claim/unstake/unjail/set_commission 手续费可从可领取收益扣
	available := n.state.Balances[tx.From]
	switch tx.Kind() {
	case TxClaim:
		available += n.state.ClaimableReward(tx.From, tx.To)
	case TxUnstake, TxUnjail, TxSetCommission:
		if st, ok := n.state.Stakes[tx.From]; ok {
			available += st.RewardUMK
		}
	}
	if available < need {
		return errors.New("insufficient balance")
	}
	if tx.Kind() == TxStake {
		if n.state.Tombstoned[tx.From] {
			return errors.New("validator tombstoned for double-signing")
		}
		if st, ok := n.state.Stakes[tx.From]; ok && st.Unbonding {
			return errors.New("account is unbonding")
		}
	}
	if tx.Kind() == TxUnstake {
		st, ok := n.state.Stakes[tx.From]
		if !ok || st.AmountUMK <= 0 || st.Unbonding {
			return errors.New("no active stake to unstake")
		}
	}
	if tx.Kind() == TxUnjail {
		st, ok := n.state.Stakes[tx.From]
		if !ok || !st.Jailed || st.Unbonding {
			return errors.New("validator is not jailed")
		}
		if n.state.Height+1 < st.JailEndHeight {
			return fmt.Errorf("jail not over until height %d", st.JailEndHeight)
		}
	}
	if tx.Kind() == TxEvidence {
		ev := tx.Evidence
		if ev.Height > n.state.Height+1 {
			return errors.New("evidence height in the future")
		}
		if n.state.SlashedEvidence[ev.ID()] {
			return errors.New("evidence already slashed for this validator and height")
		}
		st, ok := n.state.Stakes[ev.Validator]
		if !ok || st.AmountUMK <= 0 {
			return errors.New("evidence validator has no stake to slash")
		}
		if st.PubKeyHex != ev.PubKeyHex || st.MLDSAPubHex != ev.MLDSAPubKeyHex {
			return errors.New("evidence pubkeys do not match validator stake entry")
		}
	}
	n.mempool[tx.ID()] = tx
	return nil
}

// SubmitTx 本地提交交易：入 mempool 并广播给 peers
func (n *Node) SubmitTx(tx *Tx) error {
	if err := n.addToMempool(tx); err != nil {
		return err
	}
	payload, _ := json.Marshal(tx)
	n.gossipOnce("tx:"+tx.ID(), &msgEnvelope{Type: "tx", From: n.ID(), Payload: payload}, nil)
	n.logger.Printf("收到交易 %s type=%s from=%s to=%s amount=%d umk fee=%d umk nonce=%d",
		tx.ID()[:12], tx.Kind(), tx.From, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce)
	return nil
}
