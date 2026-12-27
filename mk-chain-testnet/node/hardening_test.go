package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// ---------- P2P 握手认证 ----------

func TestVerifyHello(t *testing.T) {
	key, _ := GenerateKey("peer1")
	nonce := "0123456789abcdef0123456789abcdef"
	_, ownEph, _ := newEphemeralKey()  // 验签方（本端）临时公钥
	_, peerEph, _ := newEphemeralKey() // hello 发送方临时公钥
	h := &helloMsg{NodeID: key.Address, Listen: "127.0.0.1:26656", Height: 7, LastHash: "abc",
		ChainID: types.ChainID, PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex,
		EphPubKeyHex: peerEph}
	edSig, mlSig, err := key.SignHybrid(helloSignBytes(types.ChainID, nonce, ownEph, h))
	if err != nil {
		t.Fatal(err)
	}
	h.SigHex, h.MLDSASigHex = edSig, mlSig
	if err := verifyHello(types.ChainID, nonce, ownEph, h); err != nil {
		t.Fatalf("valid hello rejected: %v", err)
	}
	// 重放旧 hello（challenge 不同）应被拒
	if err := verifyHello(types.ChainID, "ffffffffffffffffffffffffffffffff", ownEph, h); err == nil {
		t.Error("replayed hello with wrong challenge should be rejected")
	}
	// 篡改高度应被拒
	bad := *h
	bad.Height = 999
	if err := verifyHello(types.ChainID, nonce, ownEph, &bad); err == nil {
		t.Error("tampered hello should be rejected")
	}
	// 冒充他人地址（公钥与地址不符）应被拒
	other, _ := GenerateKey("peer2")
	bad2 := *h
	bad2.NodeID = other.Address
	if err := verifyHello(types.ChainID, nonce, ownEph, &bad2); err == nil {
		t.Error("hello with mismatched node_id should be rejected")
	}
	// 缺 ML-DSA 签名应被拒
	bad3 := *h
	bad3.MLDSASigHex = ""
	if err := verifyHello(types.ChainID, nonce, ownEph, &bad3); err == nil {
		t.Error("hello without mldsa signature should be rejected")
	}
	// 链ID 不符应被拒
	if err := verifyHello(types.MainnetChainID, nonce, ownEph, h); err == nil {
		t.Error("hello for other chain should be rejected")
	}
}

func startHardeningNode(t *testing.T, mutate func(*Config)) *Node {
	t.Helper()
	g, valKeys, _ := testGenesis(t, 4)
	cfg := Config{
		Genesis: g, Key: valKeys[0], Listen: "127.0.0.1:0",
		DataDir: t.TempDir(), BlockTime: time.Hour, // 不出块，只测连接层
		Logger: log.New(io.Discard, "", 0),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	n, err := NewNode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Stop)
	return n
}

// expectClosed 读连接直到对方关闭（EOF/重置），超时则失败。
// 先把对方发来的 challenge 等数据读掉。
func expectClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	for {
		_, err := conn.Read(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("connection not closed by peer within 3s")
			}
			return // EOF / reset = 已断开
		}
	}
}

func TestP2PUnauthenticatedRejected(t *testing.T) {
	n := startHardeningNode(t, nil)
	addr := n.listener.Addr().String()

	// 未认证直接发 vote 消息 -> 断开
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	env, _ := json.Marshal(map[string]any{"type": "vote", "from": "mapk1fake", "payload": json.RawMessage(`{}`)})
	conn.Write(append(env, '\n'))
	expectClosed(t, conn)

	// 伪造 hello（无有效双签）-> 断开
	conn2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	// 先读 challenge
	conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(conn2).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chEnv msgEnvelope
	if json.Unmarshal(line, &chEnv) != nil || chEnv.Type != "challenge" {
		t.Fatalf("expected challenge, got %s", line)
	}
	fake, _ := GenerateKey("fake")
	hello, _ := json.Marshal(helloMsg{NodeID: fake.Address, ChainID: types.ChainID,
		PubKeyHex: fake.PubKeyHex, MLDSAPubKeyHex: fake.MLDSAPubHex,
		SigHex: strings.Repeat("00", 64), MLDSASigHex: strings.Repeat("00", 2420)})
	env2, _ := json.Marshal(msgEnvelope{Type: "hello", From: fake.Address, Payload: hello})
	conn2.Write(append(env2, '\n'))
	expectClosed(t, conn2)
}

func TestP2PMessageSizeAndPerIPLimit(t *testing.T) {
	n := startHardeningNode(t, func(c *Config) {
		c.MaxMessageBytes = 4096
		c.MaxPeersPerIP = 2
	})
	addr := n.listener.Addr().String()

	// 超大单条消息 -> 断开
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write(bytes.Repeat([]byte("x"), 8192)) // 无换行，超过 4096 上限
	expectClosed(t, conn)
	conn.Close()

	// 单 IP 连接数上限 2：第 3 条连接被拒（读到关闭）
	var conns []net.Conn
	for i := 0; i < 2; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		defer c.Close()
	}
	time.Sleep(200 * time.Millisecond) // 等服务端注册前两条
	c3, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	expectClosed(t, c3)
}

// ---------- API 限流与请求体上限 ----------

func TestAPIRateLimitAndBodyCap(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	n, err := NewNode(Config{Genesis: g, Key: valKeys[0], DataDir: t.TempDir(),
		Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.apiHandler())
	defer srv.Close()

	// 请求体超 64KB -> 413
	big := append([]byte(`{"pad":"`), bytes.Repeat([]byte("x"), 100<<10)...)
	big = append(big, []byte(`"}`)...)
	resp, err := http.Post(srv.URL+"/tx", "application/json", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body code=%d, want 413", resp.StatusCode)
	}

	// POST /tx 写额度：突发 20，之后 429（前面的 413 已消耗 1 个令牌）
	got429 := false
	for i := 0; i < 30; i++ {
		resp, err := http.Post(srv.URL+"/tx", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Error("POST /tx should hit 429 after burst allowance")
	}

	// 读额度独立：写被限后读接口仍可用；读突发 120 后 429
	gotRead429 := false
	for i := 0; i < 200; i++ {
		resp, err := http.Get(srv.URL + "/status")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if i == 0 && resp.StatusCode != 200 {
			t.Fatalf("read should still work after write limit, code=%d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			gotRead429 = true
			break
		}
	}
	if !gotRead429 {
		t.Error("GET /status should hit 429 after burst allowance")
	}
}

// ---------- redelegate ----------

func TestRedelegate(t *testing.T) {
	s, keys, alice, src := setupDelegation(t) // alice 委托 1000 MK 给 src
	s.RedelegateCooldownBlocks = 5
	var dst *KeyFile
	for _, k := range keys {
		if k.Address != src.Address && k.Address != alice.Address {
			dst = k
			break
		}
	}
	nonce := s.Nonces[alice.Address]
	balBefore := s.Balances[alice.Address]
	srcRewardBefore := s.ClaimableReward(alice.Address, src.Address)

	// 转 400 MK 到 dst：不经解绑、总额不变、权重转移、源收益保留
	tx, _ := SignRedelegateTx(alice, src.Address, dst.Address, 400_000_000, types.MinFeeUMK, nonce)
	applyTestBlock(t, s, keys, tx)
	if got := s.Delegations[src.Address][alice.Address].AmountUMK; got != 600_000_000 {
		t.Errorf("src delegation = %d, want 600 MK", got)
	}
	if got := s.Delegations[dst.Address][alice.Address].AmountUMK; got != 400_000_000 {
		t.Errorf("dst delegation = %d, want 400 MK", got)
	}
	if s.TotalDelegatedUMK != 1_000_000_000 {
		t.Errorf("total delegated = %d, want unchanged 1000 MK", s.TotalDelegatedUMK)
	}
	if s.Balances[alice.Address] != balBefore-types.MinFeeUMK {
		t.Errorf("alice balance should only pay fee, got %d want %d", s.Balances[alice.Address], balBefore-types.MinFeeUMK)
	}
	if s.ClaimableReward(alice.Address, src.Address) < srcRewardBefore {
		t.Error("accrued reward at source should be preserved")
	}
	lockEnd := s.RedelegationLocks[alice.Address][dst.Address]
	if lockEnd != s.Height+5 {
		t.Errorf("cooldown lock end = %d, want height+5=%d", lockEnd, s.Height+5)
	}

	// 冷却期内从 dst 再转出 -> 拒绝
	nonce++
	tx2, _ := SignRedelegateTx(alice, dst.Address, src.Address, 100_000_000, types.MinFeeUMK, nonce)
	if err := s.CheckTxAgainst(tx2); err == nil {
		t.Error("redelegate during cooldown should be rejected")
	}
	// 同验证者转 -> 拒绝（VerifyBasic）
	tx3, _ := SignRedelegateTx(alice, src.Address, src.Address, 100_000_000, types.MinFeeUMK, nonce)
	if err := tx3.VerifyBasic(); err == nil {
		t.Error("redelegate to same validator should be rejected")
	}
	// 低于最低 1 MK 且非全额 -> 拒绝
	tx4, _ := SignRedelegateTx(alice, src.Address, dst.Address, 500_000, types.MinFeeUMK, nonce)
	if err := s.CheckTxAgainst(tx4); err == nil {
		t.Error("redelegate below 1 MK (not full) should be rejected")
	}
	// 超过源委托额 -> 拒绝
	tx5, _ := SignRedelegateTx(alice, src.Address, dst.Address, 601_000_000, types.MinFeeUMK, nonce)
	if err := s.CheckTxAgainst(tx5); err == nil {
		t.Error("redelegate above source delegation should be rejected")
	}
	// 目标不是合格验证者 -> 拒绝
	bob, _ := GenerateKey("bob")
	tx6, _ := SignRedelegateTx(alice, src.Address, bob.Address, 100_000_000, types.MinFeeUMK, nonce)
	if err := s.CheckTxAgainst(tx6); err == nil {
		t.Error("redelegate to non-validator should be rejected")
	}

	// 冷却期满后可从 dst 转回
	for s.Height < lockEnd {
		applyTestBlock(t, s, keys)
	}
	tx7, _ := SignRedelegateTx(alice, dst.Address, src.Address, 400_000_000, types.MinFeeUMK, nonce)
	applyTestBlock(t, s, keys, tx7)
	if got := s.Delegations[src.Address][alice.Address].AmountUMK; got != 1_000_000_000 {
		t.Errorf("src delegation after return = %d, want 1000 MK", got)
	}
	if got := s.Delegations[dst.Address][alice.Address].AmountUMK; got != 0 {
		t.Errorf("dst delegation after return = %d, want 0", got)
	}
}

func TestRedelegateGenesisParam(t *testing.T) {
	g, _, _ := testGenesis(t, 4)
	if g.RedelegateCooldown() != DefaultRedelegateCooldownBlocks {
		t.Errorf("default cooldown = %d, want %d", g.RedelegateCooldown(), DefaultRedelegateCooldownBlocks)
	}
	g.RedelegateCooldownBlocks = 123
	if g.RedelegateCooldown() != 123 {
		t.Error("genesis cooldown param not honored")
	}
	g.RedelegateCooldownBlocks = -1
	if err := g.Validate(); err == nil {
		t.Error("negative cooldown should fail genesis validation")
	}
}
