package node

import (
	"bufio"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	mapkcrypto "github.com/mapk/mapk-chain/crypto"
	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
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
	// PruneKeepBlocks 保留完整签名数据的最近区块数，窗口外区块剥离
	// 投票与提议者签名（见 storage.go）。0 = 归档模式，永不修剪，
	// 可为新节点提供完整同步；修剪过的节点会拒绝修剪区的同步请求
	// 并明确报错，新节点须改从归档节点同步。CLI 默认
	// DefaultPruneKeepBlocks，库内零值保持归档（安全默认）。
	PruneKeepBlocks int64
	// ---- P2P 防护（0 = 默认值）----
	MaxPeersPerIP    int           // 单 IP 连接数上限，默认 16（同机多节点双向连接需留余量）
	MaxPeers         int           // 总连接数上限，默认 64
	MaxMessageBytes  int           // 单条 P2P 消息大小上限，默认 16MiB，超限断开
	HandshakeTimeout time.Duration // 握手认证超时，默认 10 秒
	ReadTimeout      time.Duration // 已认证连接读空闲超时，默认 90 秒（有 ping 保活）
}

type msgEnvelope struct {
	Type    string          `json:"type"`
	From    string          `json:"from"`
	Payload json.RawMessage `json:"payload"`
}

// P2P 握手：连接建立后双方各发一个随机 challenge，对方须回 hello——
// 带节点混合公钥，并对 challenge + 身份字段做 Ed25519+ML-DSA 双签。
// 验签通过（且地址由公钥派生、链ID 一致）才算认证，未认证连接的
// 其他消息一律丢弃；伪造节点/旧版无签名 hello 直接断开。
type challengeMsg struct {
	Nonce        string `json:"nonce"`
	EphPubKeyHex string `json:"eph_pubkey_hex"` // 临时 X25519 公钥（传输加密密钥交换，必填）
}

type helloMsg struct {
	NodeID         string `json:"node_id"`
	Listen         string `json:"listen"`
	Height         int64  `json:"height"`
	LastHash       string `json:"last_hash"`
	ChainID        string `json:"chain_id"`
	PubKeyHex      string `json:"pubkey_hex"`
	MLDSAPubKeyHex string `json:"mldsa_pubkey_hex"`
	EphPubKeyHex   string `json:"eph_pubkey_hex"` // 本端临时 X25519 公钥，须与 challenge 中一致
	SigHex         string `json:"sig_hex"`
	MLDSASigHex    string `json:"mldsa_sig_hex"`
}

// helloSignBytes 双签覆盖 challenge + 双方临时公钥：中间人替换任一端
// 密钥交换公钥都会使验签失败（peerEphHex 为签名者眼中对方的临时公钥）。
func helloSignBytes(chainID, nonce, peerEphHex string, h *helloMsg) []byte {
	return []byte(fmt.Sprintf("%s|v3|hello|%s|%s|%s|%d|%s|%s|%s",
		EffectiveChainID(chainID), nonce, h.NodeID, h.Listen, h.Height, h.LastHash, h.EphPubKeyHex, peerEphHex))
}

// verifyHello 校验 hello 双签与身份：地址须由混合公钥派生，签名须覆盖
// 本端发出的 challenge（防重放旧 hello 冒充节点）。
func verifyHello(chainID, nonce, ownEphHex string, h *helloMsg) error {
	if eph, err := hex.DecodeString(h.EphPubKeyHex); err != nil || len(eph) != 32 {
		return errors.New("hello missing/bad ephemeral x25519 pubkey: encrypted transport required, plaintext nodes rejected")
	}
	if EffectiveChainID(h.ChainID) != EffectiveChainID(chainID) {
		return fmt.Errorf("hello chain_id %q does not match this chain %q", h.ChainID, chainID)
	}
	pub, err := hex.DecodeString(h.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("hello bad ed25519 pubkey")
	}
	mlPub, err := hex.DecodeString(h.MLDSAPubKeyHex)
	if err != nil || len(mlPub) != mapkcrypto.MLDSAPublicKeySize {
		return errors.New("hello missing/bad mldsa pubkey: hybrid signature required")
	}
	if AddressFromPubKeys(pub, mlPub) != h.NodeID {
		return errors.New("hello node_id does not match hybrid pubkeys")
	}
	sig, err := hex.DecodeString(h.SigHex)
	if err != nil {
		return errors.New("hello bad ed25519 signature encoding")
	}
	mlSig, err := hex.DecodeString(h.MLDSASigHex)
	if err != nil || len(mlSig) != mapkcrypto.MLDSASignatureSize {
		return errors.New("hello missing/bad mldsa signature: hybrid signature required")
	}
	if !mapkcrypto.VerifyHybrid(pub, mlPub, helloSignBytes(chainID, nonce, ownEphHex, h), sig, mlSig) {
		return errors.New("hello hybrid signature verification failed")
	}
	return nil
}

type syncRequest struct {
	FromHeight int64 `json:"from_height"`
}

type syncResponse struct {
	Blocks []*CommittedBlock `json:"blocks"`
}

// syncErrorMsg 同步拒绝通知：请求区间落入本机已修剪区时明确告知
// 请求方改从归档节点同步，而不是发残缺区块让对方静默降标准。
type syncErrorMsg struct {
	FromHeight         int64  `json:"from_height"`
	EarliestFullHeight int64  `json:"earliest_full_height"`
	Reason             string `json:"reason"`
}

type peerConn struct {
	conn      net.Conn
	mu        sync.Mutex
	id        string // 认证通过后的对端节点地址
	ip        string // 对端 IP（连接数限额用）
	challenge string // 本端发出的握手 challenge（hex）
	authed    bool
	// ---- 传输加密 ----
	ephPriv    *ecdh.PrivateKey // 本端临时 X25519 私钥（每连接一对，前向保密）
	ephPubHex  string
	peerEphHex string // 对端临时公钥（challenge 携带，hello 须一致）
	sendAEAD   cipher.AEAD
	recvAEAD   cipher.AEAD
	sendSeq    int64
	recvSeq    int64
	encrypted  bool // 认证通过后发送走加密帧（握手 challenge/hello 为明文）
}

func (p *peerConn) send(env *msgEnvelope) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b []byte
	var err error
	if p.encrypted {
		p.sendSeq++
		b, err = sealFrame(p.sendAEAD, []byte(p.ephPubHex), p.sendSeq, env)
	} else {
		b, err = json.Marshal(env)
	}
	if err != nil {
		return
	}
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

	mu           sync.Mutex
	state        *State
	blocks       []*CommittedBlock
	mempool      map[string]*Tx
	txIndex      map[string]*txIndexEntry    // 已确认交易索引，启动时由区块重建、确认时增量更新
	proposals    map[string]*Block           // blockHash -> block（当前高度）
	votes        map[string]map[string]*Vote // blockHash -> voter -> vote
	lastVotes    map[string]*Vote            // 最新已确认区块的投票（下一块写入 prev_voters）
	voteHist     map[string]*Vote            // "height|round|voter" -> 首见投票（同轮次双签检测）
	propHist     map[string]*Block           // "height|round|proposer" -> 首见提议（同轮次双签检测）
	votedHeight  int64
	votedRound   int64 // 本高度已投票的轮次；更高轮次可改投（-1 = 本高度未投）
	votedHash    string
	round        int64
	roundStart   time.Time // 当前轮次开始时刻（轮次超时判定，与 round 数值解耦）
	heightStart  time.Time
	proposed     map[string]bool // height/round 已提议
	seen         map[string]bool // gossip 去重
	peers        map[*peerConn]bool
	pruneRunning bool // 异步修剪进行中（持 mu 读写）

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
	if cfg.MaxPeersPerIP <= 0 {
		cfg.MaxPeersPerIP = 16
	}
	if cfg.MaxPeers <= 0 {
		cfg.MaxPeers = 64
	}
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = 16 << 20
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = 90 * time.Second
	}
	if _, err := cfg.Key.HybridKey(); err != nil {
		return nil, err
	}
	state, blocks, err := LoadChain(cfg.Genesis, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	// 启动时按当前修剪窗口收紧一次（运维调小 --prune-keep-blocks 后
	// 重启即生效，不必等运行中修剪周期）。归档模式（0）跳过。
	if cutoff := pruneCutoff(state.Height, cfg.PruneKeepBlocks); cutoff > 0 {
		newly := 0
		for _, cb := range blocks {
			if cb.Block.Height <= cutoff && !cb.Block.Pruned {
				stripForPrune(cb)
				newly++
			}
		}
		if _, err := PruneChainFile(cfg.DataDir, cfg.PruneKeepBlocks, state.Height); err != nil {
			return nil, fmt.Errorf("startup prune: %w", err)
		}
		if newly > 0 {
			cfg.Logger.Printf("启动修剪：剥离 %d 个旧区块的投票/签名（保留最近 %d 块完整数据）", newly, cfg.PruneKeepBlocks)
		}
	}
	n := &Node{
		cfg: cfg, logger: cfg.Logger,
		state: state, blocks: blocks, txIndex: map[string]*txIndexEntry{},
		mempool: map[string]*Tx{}, proposals: map[string]*Block{},
		votes: map[string]map[string]*Vote{}, proposed: map[string]bool{},
		lastVotes: map[string]*Vote{}, voteHist: map[string]*Vote{}, propHist: map[string]*Block{},
		seen: map[string]bool{}, peers: map[*peerConn]bool{},
		votedRound: -1, roundStart: time.Now(),
		heightStart: time.Now(), done: make(chan struct{}),
	}
	for _, cb := range blocks {
		for _, tx := range cb.Block.Txs {
			n.txIndex[tx.ID()] = &txIndexEntry{height: cb.Block.Height, tx: tx}
		}
		for _, v := range cb.Votes {
			n.voteHist[fmt.Sprintf("%d|%d|%s", v.Height, v.Round, v.Voter)] = v
		}
		if !cb.Block.Pruned {
			// 修剪区块提议签名已剥离，进双签历史也拼不出证据，不收录
			n.propHist[fmt.Sprintf("%d|%d|%s", cb.Block.Height, cb.Block.Round, cb.Block.Proposer)] = cb.Block
		}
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
		n.apiSrv = &http.Server{
			Addr: n.cfg.APIAddr, Handler: n.apiHandler(),
			ReadHeaderTimeout: 5 * time.Second, // 防慢速请求头占用
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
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

func remoteIP(conn net.Conn) string {
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		return addr.IP.String()
	}
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return conn.RemoteAddr().String()
	}
	return host
}

// registerConn 注册新连接：先查总连接数/单 IP 连接数上限（超限直接断开，
// 防连接洪泛），再发随机 challenge 等对方双签 hello 认证。
func (n *Node) registerConn(conn net.Conn) {
	ip := remoteIP(conn)
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		conn.Close()
		return
	}
	ephPriv, ephPubHex, err := newEphemeralKey()
	if err != nil {
		conn.Close()
		return
	}
	p := &peerConn{conn: conn, ip: ip, challenge: hex.EncodeToString(nonceBytes),
		ephPriv: ephPriv, ephPubHex: ephPubHex}
	n.mu.Lock()
	sameIP := 0
	for other := range n.peers {
		if other.ip == ip {
			sameIP++
		}
	}
	if len(n.peers) >= n.cfg.MaxPeers || sameIP >= n.cfg.MaxPeersPerIP {
		n.mu.Unlock()
		n.logger.Printf("拒绝连接 %s：超过连接上限（总 %d，单IP %d）", conn.RemoteAddr(), n.cfg.MaxPeers, n.cfg.MaxPeersPerIP)
		conn.Close()
		return
	}
	n.peers[p] = true
	n.mu.Unlock()
	payload, _ := json.Marshal(challengeMsg{Nonce: p.challenge, EphPubKeyHex: p.ephPubHex})
	p.send(&msgEnvelope{Type: "challenge", From: n.ID(), Payload: payload})
	go n.readLoop(p)
	go n.pingLoop(p)
}

// pingLoop 已认证连接定期 ping 保活（读空闲超时内有流量）；
// 未认证连接由握手超时断开，不发 ping。
func (n *Node) pingLoop(p *peerConn) {
	interval := n.cfg.ReadTimeout / 3
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-n.done:
			return
		case <-ticker.C:
			n.mu.Lock()
			_, alive := n.peers[p]
			authed := p.authed
			n.mu.Unlock()
			if !alive {
				return
			}
			if authed {
				p.send(&msgEnvelope{Type: "ping", From: n.ID()})
			}
		}
	}
}

// sendHello 回应对方 challenge：带混合公钥并对 challenge 双签
func (n *Node) sendHello(p *peerConn, nonce, peerEphHex string) {
	n.mu.Lock()
	height, lastHash := n.state.Height, n.state.LastHash
	n.mu.Unlock()
	h := helloMsg{
		NodeID: n.ID(), Listen: n.cfg.Listen, Height: height, LastHash: lastHash,
		ChainID: n.cfg.Genesis.ChainID, PubKeyHex: n.cfg.Key.PubKeyHex, MLDSAPubKeyHex: n.cfg.Key.MLDSAPubHex,
		EphPubKeyHex: p.ephPubHex,
	}
	edSig, mlSig, err := n.cfg.Key.SignHybrid(helloSignBytes(n.cfg.Genesis.ChainID, nonce, peerEphHex, &h))
	if err != nil {
		n.logger.Printf("hello 双签失败: %v", err)
		return
	}
	h.SigHex, h.MLDSASigHex = edSig, mlSig
	payload, _ := json.Marshal(h)
	p.send(&msgEnvelope{Type: "hello", From: n.ID(), Payload: payload})
}

// readLineLimited 读一行并限制大小：超过上限返回错误（调用方断开连接），
// 防单条超大消息吃爆内存。
func readLineLimited(reader *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxBytes {
			return nil, fmt.Errorf("p2p message exceeds %d bytes", maxBytes)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

func (n *Node) readLoop(p *peerConn) {
	defer func() {
		n.mu.Lock()
		delete(n.peers, p)
		n.mu.Unlock()
		p.conn.Close()
	}()
	bufSize := 64 * 1024
	if n.cfg.MaxMessageBytes < bufSize {
		bufSize = n.cfg.MaxMessageBytes + 1 // 让超限在读满上限时立即触发，而非等换行
	}
	reader := bufio.NewReaderSize(p.conn, bufSize)
	// 握手阶段用短超时：迟迟不认证的连接直接断开（防慢速占用）
	p.conn.SetReadDeadline(time.Now().Add(n.cfg.HandshakeTimeout))
	for {
		line, err := readLineLimited(reader, n.cfg.MaxMessageBytes)
		if len(line) > 0 {
			env, ok := n.decodeFrame(p, line)
			if !ok {
				return // 密文篡改/重放/明文业务消息，断开
			}
			if env != nil && !n.handleMsg(p, env) {
				return // 认证失败等原因主动断开
			}
			// 每收到一条消息刷新读超时：未认证用握手超时，已认证用空闲超时
			timeout := n.cfg.HandshakeTimeout
			if p.authed {
				timeout = n.cfg.ReadTimeout
			}
			p.conn.SetReadDeadline(time.Now().Add(timeout))
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				select {
				case <-n.done:
				default:
					n.logger.Printf("断开连接 %s id=%s: %v", p.conn.RemoteAddr(), p.id, err)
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
		if p != except && p.authed {
			peers = append(peers, p)
		}
	}
	n.mu.Unlock()
	// 转发时把 From 改为本节点：接收方校验 From 必须等于已认证的对端身份，
	// 原始发送者信息在 payload 的签名里（投票/提议/交易均自带双签）。
	relay := *env
	relay.From = n.ID()
	for _, p := range peers {
		p.send(&relay)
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

// serveSync 处理同步请求：从 fromHeight 起最多发 500 块。
// 若 fromHeight 落入本机已修剪区，明确拒绝并告知最早完整高度——
// 请求方须改从归档节点（--prune-keep-blocks 0）同步，本机绝不
// 发送剥离签名的残缺区块让对方降低验证标准。
func (n *Node) serveSync(p *peerConn, fromHeight int64) {
	n.mu.Lock()
	earliest := EarliestFullHeight(n.blocks)
	if fromHeight < earliest {
		n.mu.Unlock()
		payload, _ := json.Marshal(syncErrorMsg{
			FromHeight:         fromHeight,
			EarliestFullHeight: earliest,
			Reason:             "requested range is pruned on this node (votes/signatures stripped); sync from an archive node (--prune-keep-blocks 0)",
		})
		p.send(&msgEnvelope{Type: "sync_error", From: n.ID(), Payload: payload})
		n.logger.Printf("拒绝同步请求 from=%s height=%d：本机已修剪至 %d（最早完整高度 %d），对方须从归档节点同步", p.id, fromHeight, earliest-1, earliest)
		return
	}
	var toSend []*CommittedBlock
	for _, cb := range n.blocks {
		if cb.Block.Height >= fromHeight && len(toSend) < 500 {
			toSend = append(toSend, cb)
		}
	}
	n.mu.Unlock()
	if len(toSend) > 0 {
		n.sendSyncBlocks(p, toSend)
	}
}

// sendSyncBlocks 分批发送同步区块（每批最多 50 块），避免单条消息超上限
func (n *Node) sendSyncBlocks(p *peerConn, blocks []*CommittedBlock) {
	for i := 0; i < len(blocks); i += 50 {
		end := i + 50
		if end > len(blocks) {
			end = len(blocks)
		}
		resp, _ := json.Marshal(syncResponse{Blocks: blocks[i:end]})
		p.send(&msgEnvelope{Type: "sync_response", From: n.ID(), Payload: resp})
	}
}

// decodeFrame 解码一帧：加密帧验 AEAD+序号；明文帧只允许握手阶段的
// challenge/hello，认证后明文业务消息一律断开（旧明文节点不兼容）。
// 返回 (nil, true) 表示忽略该帧（如无法解析的明文握手垃圾）。
func (n *Node) decodeFrame(p *peerConn, line []byte) (*msgEnvelope, bool) {
	trimmed := strings.TrimSpace(string(line))
	if strings.HasPrefix(trimmed, encFramePrefix) {
		if p.recvAEAD == nil {
			n.logger.Printf("拒绝加密帧 %s：尚未收到对端临时公钥", p.conn.RemoteAddr())
			return nil, false
		}
		env, seq, err := openFrame(p.recvAEAD, []byte(p.peerEphHex), []byte(trimmed), p.recvSeq)
		if err != nil {
			n.logger.Printf("断开连接 %s id=%s: %v", p.conn.RemoteAddr(), p.id, err)
			return nil, false
		}
		p.recvSeq = seq
		return env, true
	}
	if p.authed {
		n.logger.Printf("断开连接 %s id=%s: 明文业务消息（传输加密必填）", p.conn.RemoteAddr(), p.id)
		return nil, false
	}
	var env msgEnvelope
	if json.Unmarshal(line, &env) != nil {
		return nil, true
	}
	return &env, true
}

// handleMsg 处理一条 P2P 消息，返回 false 表示应断开连接。
// 未认证连接只接受 challenge/hello；认证后 env.From 必须与认证身份一致。
func (n *Node) handleMsg(p *peerConn, env *msgEnvelope) bool {
	if !p.authed {
		switch env.Type {
		case "challenge":
			var c challengeMsg
			if json.Unmarshal(env.Payload, &c) != nil || c.Nonce == "" {
				return false
			}
			if eph, err := hex.DecodeString(c.EphPubKeyHex); err != nil || len(eph) != 32 {
				n.logger.Printf("拒绝明文旧节点 %s：challenge 无临时 X25519 公钥（传输加密必填）", p.conn.RemoteAddr())
				return false
			}
			if p.peerEphHex != "" && p.peerEphHex != c.EphPubKeyHex {
				return false // 握手中途换密钥交换公钥，疑似中间人
			}
			if p.peerEphHex == "" {
				sendAEAD, recvAEAD, err := deriveSessionKeys(n.cfg.Genesis.ChainID, p.ephPriv, p.ephPubHex, c.EphPubKeyHex)
				if err != nil {
					return false
				}
				p.peerEphHex = c.EphPubKeyHex
				p.sendAEAD, p.recvAEAD = sendAEAD, recvAEAD
			}
			n.sendHello(p, c.Nonce, c.EphPubKeyHex)
			return true
		case "hello":
			var h helloMsg
			if json.Unmarshal(env.Payload, &h) != nil {
				return false
			}
			if p.peerEphHex == "" || h.EphPubKeyHex != p.peerEphHex {
				n.logger.Printf("拒绝节点 %s: hello 临时公钥与 challenge 不一致（疑似中间人替换）", p.conn.RemoteAddr())
				return false
			}
			if err := verifyHello(n.cfg.Genesis.ChainID, p.challenge, p.ephPubHex, &h); err != nil {
				n.logger.Printf("拒绝未认证节点 %s: %v", p.conn.RemoteAddr(), err)
				return false
			}
			if h.NodeID == n.ID() {
				return false // 连到自己
			}
			p.id = h.NodeID
			p.authed = true
			p.mu.Lock()
			p.encrypted = true // 此后发送全部加密帧
			p.mu.Unlock()
			n.logger.Printf("节点认证通过 id=%s from=%s height=%d", h.NodeID, p.conn.RemoteAddr(), h.Height)
			myHeight := n.Height()
			if h.Height > myHeight {
				req, _ := json.Marshal(syncRequest{FromHeight: myHeight + 1})
				p.send(&msgEnvelope{Type: "sync_request", From: n.ID(), Payload: req})
			} else if myHeight > h.Height {
				n.serveSync(p, h.Height+1)
			}
			return true
		default:
			return false // 未认证就发业务消息，直接断开
		}
	}
	if env.From != p.id {
		return false // 冒用他人身份发消息
	}
	switch env.Type {
	case "ping":
		// 保活，无需回应
	case "challenge", "hello":
		// 已认证后重复握手消息忽略
	case "sync_request":
		var req syncRequest
		if json.Unmarshal(env.Payload, &req) != nil {
			return true
		}
		n.serveSync(p, req.FromHeight)
	case "sync_error":
		var se syncErrorMsg
		if json.Unmarshal(env.Payload, &se) == nil {
			n.logger.Printf("同步被对端拒绝 from=%s 请求高度=%d 对方最早完整高度=%d：%s（须改连归档节点 --prune-keep-blocks 0 同步）",
				p.id, se.FromHeight, se.EarliestFullHeight, se.Reason)
		}
	case "sync_response":
		var resp syncResponse
		if json.Unmarshal(env.Payload, &resp) != nil {
			return true
		}
		for _, cb := range resp.Blocks {
			n.tryCommit(cb, p)
		}
	case "proposal":
		var b Block
		if json.Unmarshal(env.Payload, &b) != nil {
			return true
		}
		n.gossipOnce("proposal:"+b.Hash, env, p)
		n.onProposal(&b, p)
	case "vote":
		var v Vote
		if json.Unmarshal(env.Payload, &v) != nil {
			return true
		}
		n.gossipOnce("vote:"+v.BlockHash+":"+v.Voter, env, p)
		n.onVote(&v)
	case "commit":
		var cb CommittedBlock
		if json.Unmarshal(env.Payload, &cb) != nil {
			return true
		}
		n.gossipOnce("commit:"+cb.Block.Hash, env, p)
		n.tryCommit(&cb, p)
	case "tx":
		var tx Tx
		if json.Unmarshal(env.Payload, &tx) != nil {
			return true
		}
		n.gossipOnce("tx:"+tx.ID(), env, p)
		n.addToMempool(&tx)
	}
	return true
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

// maxRoundJump 单次轮次追赶允许跳过的最大轮次差。停滞恢复场景差几百轮
// 已属极端（每轮 2×BlockTime）；上限防恶意验证者签一个天文 round 把
// 全网轮次推到溢出/不可恢复（且采纳前必须验签通过，见调用方）。
const maxRoundJump = 100000

// adoptRoundLocked 轮次追赶：从对端合法提议/投票学到当前高度更高 round
// 时直接跳过去。新加入/重启节点 round 从 0 开始，若只靠本地超时同速
// 递增，永远差几百轮、提议者轮转对不齐，链永久停滞（2026-12-27 实测）。
// 调用方须先验签（提议过 ValidateAndApplyBlock、投票过 VerifyRoundBound），
// 未验证的 round 一律不采纳。返回是否发生了跳跃。
func (n *Node) adoptRoundLocked(height, round int64) bool {
	if height != n.state.Height+1 || round <= n.round {
		return false
	}
	if round-n.round > maxRoundJump {
		n.logger.Printf("拒绝轮次追赶 height=%d round=%d：跳跃超过上限 %d（疑似恶意）",
			height, round, maxRoundJump)
		return false
	}
	n.logger.Printf("轮次追赶 height=%d round %d -> %d", height, n.round, round)
	n.round = round
	n.roundStart = time.Now()
	return true
}

func (n *Node) consensusTick() {
	n.mu.Lock()
	height := n.state.Height + 1
	set := n.state.ValidatorSetFor(height)
	if !SetContains(set, n.ID()) {
		n.mu.Unlock()
		return
	}
	// 轮次超时：提议者掉线则换下一位验证者提议。
	// 以 roundStart 计时（不用 heightStart×(round+1)）：轮次追赶跳到
	// 高 round 后超时判定不被 round 数值绑架，也不会溢出。
	timeout := 2 * n.cfg.BlockTime
	if time.Since(n.roundStart) > timeout {
		n.round++
		n.roundStart = time.Now()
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
	// 校验区块对当前状态可执行（结构校验含提议者轮转与混合签名，
	// 哈希含 round，故 round 已被签名间接绑定，可作追赶依据）
	trial := n.state.Clone()
	valid := trial.ValidateAndApplyBlock(b) == nil
	if valid {
		n.proposals[b.Hash] = b
		// 轮次追赶：合法提议的 round 高于本地则跳过去对齐
		n.adoptRoundLocked(b.Height, b.Round)
	}
	// 投票规则：本轮次已投过则不重复投；更高轮次的新提议可改投
	// （旧轮次票作废于新轮次，否则各节点首票分散在不同哈希上，
	// 永远凑不齐 quorum——2026-12-27 停滞根源之一）。
	// 过时轮次（round < 本地 round）的迟到提议不投，避免票再分散。
	alreadyVoted := n.votedHeight == b.Height && b.Round <= n.votedRound
	staleRound := b.Round < n.round
	n.mu.Unlock()
	if !valid {
		n.logger.Printf("拒绝无效提议 height=%d proposer=%s", b.Height, b.Proposer)
		return
	}
	if !n.isValidatorFor(b.Height) || alreadyVoted || staleRound {
		return
	}
	// 投票并广播（投票带 round，v3 签名绑定轮次）
	v := &Vote{ChainID: n.cfg.Genesis.ChainID, Height: b.Height, Round: b.Round, BlockHash: b.Hash, Voter: n.ID(), PubKeyHex: n.cfg.Key.PubKeyHex, MLDSAPubKeyHex: n.cfg.Key.MLDSAPubHex}
	edSig, mlSig, err := n.cfg.Key.SignHybrid(v.SignBytes())
	if err != nil {
		n.logger.Printf("投票双签失败 height=%d: %v", b.Height, err)
		return
	}
	v.SigHex, v.MLDSASigHex = edSig, mlSig
	n.mu.Lock()
	if n.votedHeight == b.Height && b.Round <= n.votedRound {
		n.mu.Unlock()
		return // 并发下已投过同轮次/更高轮次，不重复投
	}
	n.votedHeight = b.Height
	n.votedRound = b.Round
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
	n.logger.Printf("⚠️ 检测到双签 validator=%s height=%d round=%d kind=%s，提交证据举报（免手续费）",
		ev.Validator, ev.Height, *ev.Round, ev.Kind)
	if err := n.SubmitTx(tx); err != nil {
		n.logger.Printf("提交证据交易失败: %v", err)
	}
}

// recordVoteForEvidence 记录投票并检测同高度同轮次冲突投票（双签）。
// 不同轮次投不同哈希是正常改投，不记录为冲突、不生成证据。
func (n *Node) recordVoteForEvidence(v *Vote) {
	key := fmt.Sprintf("%d|%d|%s", v.Height, v.Round, v.Voter)
	n.mu.Lock()
	prev, ok := n.voteHist[key]
	if !ok {
		n.voteHist[key] = v
	}
	n.mu.Unlock()
	if ok && prev.BlockHash != v.BlockHash {
		round := v.Round
		n.submitEvidence(&DoubleSignEvidence{
			Kind: "vote", Validator: v.Voter, Height: v.Height, Round: &round,
			HashA: prev.BlockHash, HashB: v.BlockHash,
			PubKeyHex: v.PubKeyHex, MLDSAPubKeyHex: v.MLDSAPubKeyHex,
			SigAHex: prev.SigHex, MLDSASigAHex: prev.MLDSASigHex,
			SigBHex: v.SigHex, MLDSASigBHex: v.MLDSASigHex,
		})
	}
}

// recordProposalForEvidence 记录提议并检测同高度同轮次冲突提议（双签）。
// 轮次超时后新提议者（或同一提议者跨轮次）提议不同区块是正常流程，
// 不同 round 不生成证据（2026-12-27 误报根源）。
func (n *Node) recordProposalForEvidence(b *Block) {
	key := fmt.Sprintf("%d|%d|%s", b.Height, b.Round, b.Proposer)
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
		round := b.Round
		n.submitEvidence(&DoubleSignEvidence{
			Kind: "proposal", Validator: b.Proposer, Height: b.Height, Round: &round,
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
	// 轮次追赶：投票 v3 签名绑定 round 且验签通过，才采纳其 round
	if v.VerifyRoundBound(set) {
		n.adoptRoundLocked(v.Height, v.Round)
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
	if len(cb.Votes) == 0 || cb.Block.ProposerSig == "" || cb.Block.ProposerMLDSASig == "" {
		// 对端发来修剪形态的残缺区块：明确拒绝，不降低验证标准
		n.logger.Printf("拒绝确认 height=%d: 区块缺投票/提议者签名（疑似修剪节点数据），须从归档节点（--prune-keep-blocks 0）同步", cb.Block.Height)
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
		key := fmt.Sprintf("%d|%d|%s", v.Height, v.Round, v.Voter)
		if prev, ok := n.voteHist[key]; ok && prev.BlockHash != v.BlockHash {
			round := v.Round
			evidences = append(evidences, &DoubleSignEvidence{
				Kind: "vote", Validator: v.Voter, Height: v.Height, Round: &round,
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
	if prev, ok := n.propHist[fmt.Sprintf("%d|%d|%s", cb.Block.Height, cb.Block.Round, cb.Block.Proposer)]; ok && prev.Hash != cb.Block.Hash {
		if st, exists := n.state.Stakes[cb.Block.Proposer]; exists {
			round := cb.Block.Round
			evidences = append(evidences, &DoubleSignEvidence{
				Kind: "proposal", Validator: cb.Block.Proposer, Height: cb.Block.Height, Round: &round,
				HashA: prev.Hash, HashB: cb.Block.Hash,
				PubKeyHex: st.PubKeyHex, MLDSAPubKeyHex: st.MLDSAPubHex,
				SigAHex: prev.ProposerSig, MLDSASigAHex: prev.ProposerMLDSASig,
				SigBHex: cb.Block.ProposerSig, MLDSASigBHex: cb.Block.ProposerMLDSASig,
			})
		}
	} else if !ok {
		n.propHist[fmt.Sprintf("%d|%d|%s", cb.Block.Height, cb.Block.Round, cb.Block.Proposer)] = cb.Block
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
			// 旧格式证据（无 round）验签不过，一并清出 mempool 防误罚
			if tx.Evidence == nil || tx.Evidence.Verify() != nil || n.state.SlashedEvidence[tx.Evidence.ID()] {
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
	n.roundStart = time.Now()
	n.votedRound = -1
	n.heightStart = time.Now()
	proposerName := n.proposerNameLocked(cb.Block.Proposer)
	n.logger.Printf("确认区块 height=%d proposer=%s txs=%d votes=%d/%d hash=%s",
		cb.Block.Height, proposerName, len(cb.Block.Txs), len(cb.Votes),
		len(set), cb.Block.Hash[:12])
	n.maybePruneAsyncLocked(cb.Block.Height)
	return true
}

// maybePruneAsyncLocked 运行中异步修剪（调用方持 mu）：每隔一段高度
// 把窗口外区块剥离投票/签名。第一阶段（读文件+写临时文件）无锁执行，
// 不阻塞共识；第二阶段持 mu 把快照后新块补进临时文件并原子 rename，
// 与 AppendBlock 互斥，不丢块。修剪间隔随窗口缩放，避免频繁重写大文件。
func (n *Node) maybePruneAsyncLocked(height int64) {
	keep := n.cfg.PruneKeepBlocks
	if keep <= 0 || n.pruneRunning {
		return
	}
	interval := keep / 5
	if interval > 10000 {
		interval = 10000
	}
	if interval < 10 {
		interval = 10
	}
	if height%interval != 0 {
		return
	}
	cutoff := pruneCutoff(height, keep)
	if cutoff <= 0 {
		return
	}
	newly := 0
	for _, cb := range n.blocks {
		if cb.Block.Height <= cutoff && !cb.Block.Pruned {
			stripForPrune(cb)
			newly++
		}
	}
	if newly == 0 {
		return
	}
	n.pruneRunning = true
	snapshotTip := height
	dataDir := n.cfg.DataDir
	go func() {
		tmpPath, fileNewly, err := preparePrunedTemp(dataDir, cutoff, snapshotTip)
		n.mu.Lock()
		defer n.mu.Unlock()
		n.pruneRunning = false
		if err != nil {
			n.logger.Printf("异步修剪失败（数据未改动，下个周期重试）: %v", err)
			return
		}
		if tmpPath == "" {
			return
		}
		var extra []*CommittedBlock
		for _, cb := range n.blocks {
			if cb.Block.Height > snapshotTip {
				extra = append(extra, cb)
			}
		}
		if err := finalizePrunedTemp(dataDir, tmpPath, extra); err != nil {
			n.logger.Printf("异步修剪收尾失败（原文件完好，下个周期重试）: %v", err)
			return
		}
		n.logger.Printf("异步修剪完成：剥离 %d 个旧区块（cutoff=%d，保留最近 %d 块完整数据）", fileNewly, cutoff, keep)
	}()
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
	if tx.Kind() == TxRedelegate {
		del := n.state.Delegations[tx.SrcValidator][tx.From]
		if del == nil || del.AmountUMK < tx.AmountUMK {
			return errors.New("insufficient delegated amount at source validator to redelegate")
		}
		if end := n.state.RedelegationLocks[tx.From][tx.SrcValidator]; end > n.state.Height+1 {
			return fmt.Errorf("redelegation cooldown: locked until height %d", end)
		}
		st, ok := n.state.Stakes[tx.To]
		if !ok || st.AmountUMK < types.ValidatorMinStakeUMK || st.Unbonding || n.state.Tombstoned[tx.To] {
			return errors.New("destination validator not eligible for redelegation")
		}
	}
	// claim/unstake/unjail/set_commission 手续费可从可领取收益扣
	available := n.state.Balances[tx.From]
	switch tx.Kind() {
	case TxSetAutoCompound:
		if del := n.state.Delegations[tx.To][tx.From]; del != nil {
			available += del.RewardUMK
		} else {
			return errors.New("no delegation at this validator to toggle auto-compound")
		}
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
	// 手续费下限（下一块）：激活前 0.01 MK，激活后浮动基础费；
	// 证据交易免手续费。低于下限不入 mempool，避免 nonce 被卡死。
	if minFee := n.state.RequiredMinFee(n.state.Height + 1); tx.FeeUMK < minFee && !(tx.Kind() == TxEvidence && tx.FeeUMK == 0) {
		return fmt.Errorf("fee %d umk below required minimum %d umk for height %d", tx.FeeUMK, minFee, n.state.Height+1)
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

// SendVoteToPeer 测试工具用：与目标节点完成双签握手+加密通道后发送一笔投票。
// （明文直发投票会被拒绝，故走正式握手与加密帧。）
func SendVoteToPeer(key *KeyFile, chainID, peer string, v *Vote) error {
	conn, err := net.DialTimeout("tcp", peer, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReaderSize(conn, 64*1024)
	sendPlain := func(env *msgEnvelope) error {
		b, err := json.Marshal(env)
		if err != nil {
			return err
		}
		_, err = conn.Write(append(b, '\n'))
		return err
	}
	ephPriv, ephPubHex, err := newEphemeralKey()
	if err != nil {
		return err
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBytes)
	payload, _ := json.Marshal(challengeMsg{Nonce: nonce, EphPubKeyHex: ephPubHex})
	if err := sendPlain(&msgEnvelope{Type: "challenge", From: key.Address, Payload: payload}); err != nil {
		return err
	}
	var peerEphHex string
	authed := false
	for !authed {
		line, err := readLineLimited(reader, 16<<20)
		if err != nil {
			return fmt.Errorf("handshake read: %w", err)
		}
		var env msgEnvelope
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		switch env.Type {
		case "challenge":
			var c challengeMsg
			if json.Unmarshal(env.Payload, &c) != nil || c.EphPubKeyHex == "" {
				return errors.New("bad challenge from peer (ephemeral key required)")
			}
			peerEphHex = c.EphPubKeyHex
			h := helloMsg{NodeID: key.Address, ChainID: chainID,
				PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex, EphPubKeyHex: ephPubHex}
			edSig, mlSig, err := key.SignHybrid(helloSignBytes(chainID, c.Nonce, c.EphPubKeyHex, &h))
			if err != nil {
				return err
			}
			h.SigHex, h.MLDSASigHex = edSig, mlSig
			hp, _ := json.Marshal(h)
			if err := sendPlain(&msgEnvelope{Type: "hello", From: key.Address, Payload: hp}); err != nil {
				return err
			}
		case "hello":
			var h helloMsg
			if json.Unmarshal(env.Payload, &h) != nil {
				return errors.New("bad hello from peer")
			}
			if peerEphHex == "" || h.EphPubKeyHex != peerEphHex {
				return errors.New("peer hello ephemeral key mismatch")
			}
			if err := verifyHello(chainID, nonce, ephPubHex, &h); err != nil {
				return err
			}
			authed = true
		}
	}
	sendAEAD, _, err := deriveSessionKeys(chainID, ephPriv, ephPubHex, peerEphHex)
	if err != nil {
		return err
	}
	vp, _ := json.Marshal(v)
	frame, err := sealFrame(sendAEAD, []byte(ephPubHex), 1, &msgEnvelope{Type: "vote", From: key.Address, Payload: vp})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond) // 等对端处理完再断开
	return nil
}
