package node

import (
	"bufio"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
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

type Node struct {
	cfg    Config
	logger *log.Logger
	priv   ed25519.PrivateKey

	mu          sync.Mutex
	state       *State
	blocks      []*CommittedBlock
	mempool     map[string]*Tx
	proposals   map[string]*Block           // blockHash -> block（当前高度）
	votes       map[string]map[string]*Vote // blockHash -> voter -> vote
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
	priv, err := cfg.Key.PrivKey()
	if err != nil {
		return nil, err
	}
	state, blocks, err := LoadChain(cfg.Genesis, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	return &Node{
		cfg: cfg, logger: cfg.Logger, priv: priv,
		state: state, blocks: blocks,
		mempool: map[string]*Tx{}, proposals: map[string]*Block{},
		votes: map[string]map[string]*Vote{}, proposed: map[string]bool{},
		seen: map[string]bool{}, peers: map[*peerConn]bool{},
		heightStart: time.Now(), done: make(chan struct{}),
	}, nil
}

func (n *Node) ID() string { return n.cfg.Key.Address }
func (n *Node) IsValidator() bool {
	return n.cfg.Genesis.IsValidator(n.cfg.Key.Address)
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
		mux := http.NewServeMux()
		mux.HandleFunc("/status", n.handleStatus)
		mux.HandleFunc("/account", n.handleAccount)
		mux.HandleFunc("/tx", n.handleTx)
		mux.HandleFunc("/block", n.handleBlock)
		n.apiSrv = &http.Server{Addr: n.cfg.APIAddr, Handler: mux}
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
	if !n.IsValidator() {
		return
	}
	n.mu.Lock()
	height := n.state.Height + 1
	// 轮次超时：提议者掉线则换下一位验证者提议
	timeout := 2 * n.cfg.BlockTime
	if time.Since(n.heightStart) > timeout*time.Duration(n.round+1) {
		n.round++
		n.logger.Printf("高度 %d 轮次超时，进入 round %d，提议者 %s",
			height, n.round, n.cfg.Genesis.ProposerFor(height, n.round).Name)
	}
	round := n.round
	proposer := n.cfg.Genesis.ProposerFor(height, round)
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
		if err := trial.applyTx(tx, n.ID()); err == nil {
			txs = append(txs, tx)
		}
	}
	b := &Block{
		Height: height, Round: round, PrevHash: n.state.LastHash,
		Timestamp: time.Now().Unix(), Proposer: n.ID(),
		RewardUMK: keeper.BlockReward(height), Txs: txs,
	}
	b.Hash = b.ComputeHash()
	b.ProposerSig = hex.EncodeToString(ed25519.Sign(n.priv, b.SignBytes()))
	n.mu.Unlock()

	payload, _ := json.Marshal(b)
	env := &msgEnvelope{Type: "proposal", From: n.ID(), Payload: payload}
	n.gossipOnce("proposal:"+b.Hash, env, nil)
	n.logger.Printf("提议区块 height=%d round=%d txs=%d hash=%s", height, round, len(txs), b.Hash[:12])
	n.onProposal(b, nil)
}

func (n *Node) onProposal(b *Block, from *peerConn) {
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
	valid := trial.ValidateAndApplyBlock(n.cfg.Genesis, b) == nil
	if valid {
		n.proposals[b.Hash] = b
	}
	alreadyVoted := n.votedHeight == b.Height
	n.mu.Unlock()
	if !valid {
		n.logger.Printf("拒绝无效提议 height=%d proposer=%s", b.Height, b.Proposer)
		return
	}
	if !n.IsValidator() || alreadyVoted {
		return
	}
	// 投票并广播
	v := &Vote{Height: b.Height, BlockHash: b.Hash, Voter: n.ID(), PubKeyHex: n.cfg.Key.PubKeyHex}
	v.SigHex = hex.EncodeToString(ed25519.Sign(n.priv, v.SignBytes()))
	n.mu.Lock()
	n.votedHeight = b.Height
	n.votedHash = b.Hash
	n.mu.Unlock()
	payload, _ := json.Marshal(v)
	n.gossipOnce("vote:"+v.BlockHash+":"+v.Voter,
		&msgEnvelope{Type: "vote", From: n.ID(), Payload: payload}, nil)
	n.onVote(v)
}

func (n *Node) onVote(v *Vote) {
	if err := v.Verify(n.cfg.Genesis); err != nil {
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
	if block != nil && QuorumReached(voteCount, len(n.cfg.Genesis.Validators)) {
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
	if err := ValidateVotes(n.cfg.Genesis, cb.Block, cb.Votes); err != nil {
		n.logger.Printf("拒绝确认 height=%d: %v", cb.Block.Height, err)
		return false
	}
	if err := n.state.ValidateAndApplyBlock(n.cfg.Genesis, cb.Block); err != nil {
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
	}
	// 清理旧高度的提议/投票，重置轮次
	n.proposals = map[string]*Block{}
	n.votes = map[string]map[string]*Vote{}
	n.round = 0
	n.heightStart = time.Now()
	proposerName := cb.Block.Proposer
	for _, v := range n.cfg.Genesis.Validators {
		if v.Address == cb.Block.Proposer {
			proposerName = v.Name
		}
	}
	n.logger.Printf("确认区块 height=%d proposer=%s txs=%d votes=%d/%d hash=%s",
		cb.Block.Height, proposerName, len(cb.Block.Txs), len(cb.Votes),
		len(n.cfg.Genesis.Validators), cb.Block.Hash[:12])
	return true
}

// ---------- mempool 与交易提交 ----------

func (n *Node) addToMempool(tx *Tx) error {
	if err := tx.VerifyBasic(); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if tx.Nonce < n.state.Nonces[tx.From] {
		return errors.New("nonce too low (already executed)")
	}
	if n.state.Balances[tx.From] < tx.AmountUMK+tx.FeeUMK {
		return errors.New("insufficient balance")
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
	n.logger.Printf("收到交易 %s from=%s to=%s amount=%d umk fee=%d umk nonce=%d",
		tx.ID()[:12], tx.From, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce)
	return nil
}

// ---------- HTTP API ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (n *Node) handleStatus(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	writeJSON(w, map[string]any{
		"chain_id": n.cfg.Genesis.ChainID, "node": n.cfg.Key.Name, "address": n.ID(),
		"validator": n.IsValidator(), "height": n.state.Height, "last_hash": n.state.LastHash,
		"validators": len(n.cfg.Genesis.Validators), "peers": len(n.peers),
		"mempool": len(n.mempool), "total_issued_umk": n.state.TotalIssuedUMK,
		"total_burned_umk": n.state.TotalBurnedUMK,
	})
}

func (n *Node) handleAccount(w http.ResponseWriter, r *http.Request) {
	addr := r.URL.Query().Get("address")
	bal, nonce := n.Balance(addr)
	writeJSON(w, map[string]any{"address": addr, "balance_umk": bal, "nonce": nonce})
}

func (n *Node) handleTx(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var tx Tx
	if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := n.SubmitTx(&tx); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"tx_id": tx.ID(), "status": "in mempool"})
}

func (n *Node) handleBlock(w http.ResponseWriter, r *http.Request) {
	h, _ := strconv.ParseInt(r.URL.Query().Get("height"), 10, 64)
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, cb := range n.blocks {
		if cb.Block.Height == h {
			writeJSON(w, cb)
			return
		}
	}
	http.Error(w, "block not found", http.StatusNotFound)
}
