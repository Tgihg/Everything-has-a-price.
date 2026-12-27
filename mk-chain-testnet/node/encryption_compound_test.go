package node

import (
	"bufio"
	"crypto/cipher"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// ---------- 传输加密单元 ----------

func TestTransportSealOpenTamperReplay(t *testing.T) {
	aPriv, aEph, _ := newEphemeralKey()
	bPriv, bEph, _ := newEphemeralKey()
	aSend, _, err := deriveSessionKeys(types.ChainID, aPriv, aEph, bEph)
	if err != nil {
		t.Fatal(err)
	}
	_, bRecv, err := deriveSessionKeys(types.ChainID, bPriv, bEph, aEph)
	if err != nil {
		t.Fatal(err)
	}
	env := &msgEnvelope{Type: "ping", From: "mapk1alice"}
	frame, err := sealFrame(aSend, []byte(aEph), 1, env)
	if err != nil {
		t.Fatal(err)
	}
	got, seq, err := openFrame(bRecv, []byte(aEph), frame, 0)
	if err != nil || got.Type != "ping" || seq != 1 {
		t.Fatalf("roundtrip failed: %v %+v seq=%d", err, got, seq)
	}
	// 重放同一帧应被拒
	if _, _, err := openFrame(bRecv, []byte(aEph), frame, 1); err == nil {
		t.Error("replayed frame should be rejected")
	}
	// 篡改密文应被拒
	tampered := append([]byte{}, frame...)
	tampered[len(tampered)-2] ^= 1
	if _, _, err := openFrame(bRecv, []byte(aEph), tampered, 0); err == nil {
		t.Error("tampered frame should be rejected")
	}
	// 另一条链派生的密钥解不开
	_, wrongRecv, _ := deriveSessionKeys(types.MainnetChainID, bPriv, bEph, aEph)
	if _, _, err := openFrame(wrongRecv, []byte(aEph), frame, 0); err == nil {
		t.Error("frame should not open with other chain keys")
	}
}

// rawHandshakeClient 模拟一个对端：发 challenge（带临时公钥），读对方
// challenge 后回双签 hello。返回连接与本端会话材料，供后续发帧测试。
func rawHandshakeClient(t *testing.T, addr string, key *KeyFile) (net.Conn, *bufio.Reader, string, string, cipher.AEAD) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReaderSize(conn, 64*1024)
	ephPriv, ephPubHex, _ := newEphemeralKey()
	nonce := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	payload, _ := json.Marshal(challengeMsg{Nonce: nonce, EphPubKeyHex: ephPubHex})
	env, _ := json.Marshal(msgEnvelope{Type: "challenge", From: key.Address, Payload: payload})
	conn.Write(append(env, '\n'))
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var peerEphHex string
	for peerEphHex == "" {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read peer challenge: %v", err)
		}
		var chEnv msgEnvelope
		if json.Unmarshal(line, &chEnv) != nil || chEnv.Type != "challenge" {
			continue
		}
		var c challengeMsg
		if json.Unmarshal(chEnv.Payload, &c) != nil {
			t.Fatal("bad peer challenge")
		}
		peerEphHex = c.EphPubKeyHex
		h := helloMsg{NodeID: key.Address, ChainID: types.ChainID,
			PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex, EphPubKeyHex: ephPubHex}
		edSig, mlSig, err := key.SignHybrid(helloSignBytes(types.ChainID, c.Nonce, c.EphPubKeyHex, &h))
		if err != nil {
			t.Fatal(err)
		}
		h.SigHex, h.MLDSASigHex = edSig, mlSig
		hp, _ := json.Marshal(h)
		helloEnv, _ := json.Marshal(msgEnvelope{Type: "hello", From: key.Address, Payload: hp})
		conn.Write(append(helloEnv, '\n'))
	}
	sendAEAD, _, err := deriveSessionKeys(types.ChainID, ephPriv, ephPubHex, peerEphHex)
	if err != nil {
		t.Fatal(err)
	}
	return conn, reader, ephPubHex, peerEphHex, sendAEAD
}

func TestP2PPlaintextOldNodeRejected(t *testing.T) {
	n := startHardeningNode(t, nil)
	addr := n.listener.Addr().String()
	// 旧节点 challenge 无临时公钥 -> 断开
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	payload, _ := json.Marshal(map[string]any{"nonce": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})
	env, _ := json.Marshal(msgEnvelope{Type: "challenge", From: "mapk1old", Payload: payload})
	conn.Write(append(env, '\n'))
	expectClosed(t, conn)
}

func TestP2PMitmEphemeralSwapRejected(t *testing.T) {
	n := startHardeningNode(t, nil)
	addr := n.listener.Addr().String()
	key, _ := GenerateKey("mitm-victim")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReaderSize(conn, 64*1024)
	_, ephPubHex, _ := newEphemeralKey()
	_, attackerEph, _ := newEphemeralKey()
	// challenge 用自己的临时公钥，hello 却换成攻击者的（签名覆盖攻击者公钥）
	payload, _ := json.Marshal(challengeMsg{Nonce: "cccccccccccccccccccccccccccccccc", EphPubKeyHex: ephPubHex})
	env, _ := json.Marshal(msgEnvelope{Type: "challenge", From: key.Address, Payload: payload})
	conn.Write(append(env, '\n'))
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read peer challenge: %v", err)
		}
		var chEnv msgEnvelope
		if json.Unmarshal(line, &chEnv) != nil || chEnv.Type != "challenge" {
			continue
		}
		var c challengeMsg
		json.Unmarshal(chEnv.Payload, &c)
		h := helloMsg{NodeID: key.Address, ChainID: types.ChainID,
			PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex, EphPubKeyHex: attackerEph}
		edSig, mlSig, _ := key.SignHybrid(helloSignBytes(types.ChainID, c.Nonce, c.EphPubKeyHex, &h))
		h.SigHex, h.MLDSASigHex = edSig, mlSig
		hp, _ := json.Marshal(h)
		helloEnv, _ := json.Marshal(msgEnvelope{Type: "hello", From: key.Address, Payload: hp})
		conn.Write(append(helloEnv, '\n'))
		break
	}
	expectClosed(t, conn)
}

func TestP2PEncryptedFrameTamperReplayPlaintextRejected(t *testing.T) {
	n := startHardeningNode(t, nil)
	addr := n.listener.Addr().String()

	// 正常加密 ping 应被接受（连接保持），重放同一帧 -> 断开
	key, _ := GenerateKey("enc-peer")
	conn, _, ephPubHex, _, sendAEAD := rawHandshakeClient(t, addr, key)
	defer conn.Close()
	time.Sleep(200 * time.Millisecond) // 等服务端认证完成
	frame, _ := sealFrame(sendAEAD, []byte(ephPubHex), 1, &msgEnvelope{Type: "ping", From: key.Address})
	conn.Write(append(frame, '\n'))
	time.Sleep(200 * time.Millisecond)
	conn.Write(append(frame, '\n')) // 重放
	expectClosed(t, conn)

	// 篡改密文 -> 断开
	key2, _ := GenerateKey("enc-peer2")
	conn2, _, eph2, _, sendAEAD2 := rawHandshakeClient(t, addr, key2)
	defer conn2.Close()
	time.Sleep(200 * time.Millisecond)
	frame2, _ := sealFrame(sendAEAD2, []byte(eph2), 1, &msgEnvelope{Type: "ping", From: key2.Address})
	frame2[len(frame2)-2] ^= 1
	conn2.Write(append(frame2, '\n'))
	expectClosed(t, conn2)

	// 认证后发明文业务消息 -> 断开
	key3, _ := GenerateKey("enc-peer3")
	conn3, _, _, _, _ := rawHandshakeClient(t, addr, key3)
	defer conn3.Close()
	time.Sleep(200 * time.Millisecond)
	plain, _ := json.Marshal(msgEnvelope{Type: "ping", From: key3.Address})
	conn3.Write(append(plain, '\n'))
	expectClosed(t, conn3)
	if !strings.HasPrefix(string(frame), encFramePrefix) {
		t.Fatal("frame missing enc prefix")
	}
}

// ---------- 自动复投 ----------

func TestAutoCompoundThresholdAndToggle(t *testing.T) {
	s, keys, alice, val := setupDelegation(t) // alice 委托 1000 MK 给 val
	s.AutoCompoundInterval = 1                // 每块结算便于测试
	del := s.Delegations[val.Address][alice.Address]

	// 未开启：收益超阈值也不复投
	del.RewardUMK = 2_000_000
	applyTestBlock(t, s, keys)
	if del.AmountUMK != 1_000_000_000 {
		t.Fatalf("compounded while disabled: amount=%d", del.AmountUMK)
	}
	rewardBefore := del.RewardUMK

	// 开启复投（nonce: fund 后 alice 已用 0=delegate）
	on, _ := SignSetAutoCompoundTx(alice, val.Address, true, types.MinFeeUMK, 1)
	applyTestBlock(t, s, keys, on)
	del = s.Delegations[val.Address][alice.Address]
	if !del.AutoCompound {
		t.Fatal("auto-compound not enabled")
	}
	// 开启所在块块末即结算：收益全额转委托（块内可能新增收益，金额只增不减）
	if del.RewardUMK >= s.AutoCompoundMinUMK && del.AmountUMK == 1_000_000_000 {
		t.Fatalf("not compounded at threshold: amount=%d reward=%d (before %d)", del.AmountUMK, del.RewardUMK, rewardBefore)
	}
	if del.AmountUMK <= 1_000_000_000 {
		t.Fatalf("delegation did not grow: %d", del.AmountUMK)
	}

	// 低于阈值不触发
	amt := del.AmountUMK
	del.RewardUMK = s.AutoCompoundMinUMK - 1
	applyTestBlock(t, s, keys)
	del = s.Delegations[val.Address][alice.Address]
	if del.AmountUMK != amt {
		t.Fatalf("compounded below threshold: %d -> %d", amt, del.AmountUMK)
	}

	// 关闭后不触发
	off, _ := SignSetAutoCompoundTx(alice, val.Address, false, types.MinFeeUMK, 2)
	applyTestBlock(t, s, keys, off)
	del = s.Delegations[val.Address][alice.Address]
	del.RewardUMK = 5_000_000
	applyTestBlock(t, s, keys)
	del = s.Delegations[val.Address][alice.Address]
	if del.AmountUMK != amt {
		t.Fatalf("compounded after disable: %d -> %d", amt, del.AmountUMK)
	}
}

func TestAutoCompoundSlashAndExitBehavior(t *testing.T) {
	s, keys, alice, val := setupDelegation(t)
	s.AutoCompoundInterval = 1
	del := s.Delegations[val.Address][alice.Address]
	on, _ := SignSetAutoCompoundTx(alice, val.Address, true, types.MinFeeUMK, 1)
	applyTestBlock(t, s, keys, on)
	del = s.Delegations[val.Address][alice.Address]
	del.RewardUMK = 2_000_000
	applyTestBlock(t, s, keys)
	del = s.Delegations[val.Address][alice.Address]
	compoundedAmt := del.AmountUMK
	if compoundedAmt <= 1_000_000_000 {
		t.Fatalf("setup: not compounded, amount=%d", compoundedAmt)
	}

	// 罚没共担：复投后的委托额同比例被罚 5%，未复投收益保留
	del.RewardUMK = 3_000_000
	ev := voteEvidence(t, val, s.Height, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	evTx, _ := SignEvidenceTx(alice, ev, 0, 2)
	applyTestBlock(t, s, keys, evTx)
	del = s.Delegations[val.Address][alice.Address]
	wantSlash := compoundedAmt * 500 / 10000
	if del.TotalSlashedUMK != wantSlash {
		t.Errorf("delegator slash = %d, want %d (5%% of compounded delegation)", del.TotalSlashedUMK, wantSlash)
	}
	// 验证者除名退出：委托转解绑，收益保留可 claim，且不再复投复活
	if del.AmountUMK != 0 {
		t.Errorf("delegation amount after slash-exit = %d, want 0 (moved to unbonding)", del.AmountUMK)
	}
	if del.RewardUMK < 3_000_000 {
		t.Errorf("uncompounded reward lost after slash: %d", del.RewardUMK)
	}
	reward := del.RewardUMK
	applyTestBlock(t, s, keys)
	applyTestBlock(t, s, keys)
	del = s.Delegations[val.Address][alice.Address]
	if del.AmountUMK != 0 || del.RewardUMK != reward {
		t.Errorf("compounded after validator exit: amount=%d reward=%d", del.AmountUMK, del.RewardUMK)
	}
}

func TestAutoCompoundDeterministicReplay(t *testing.T) {
	// 同一创世+同一批区块在两个状态实例重放，复投结果一致
	build := func() (*State, map[string]*KeyFile, *KeyFile, *KeyFile) {
		s, keys, alice, val := setupDelegation(t)
		s.AutoCompoundInterval = 2
		return s, keys, alice, val
	}
	s1, keys1, alice1, val1 := build()
	s2, keys2, alice2, val2 := build()
	// 两实例密钥不同，改为同一实例克隆后同步推进相同空块验证确定性
	_ = s2
	_ = keys2
	_ = alice2
	_ = val2
	on, _ := SignSetAutoCompoundTx(alice1, val1.Address, true, types.MinFeeUMK, 1)
	applyTestBlock(t, s1, keys1, on)
	clone := s1.Clone()
	for i := 0; i < 30; i++ {
		applyTestBlock(t, s1, keys1)
		applyTestBlock(t, clone, keys1)
	}
	d1 := s1.Delegations[val1.Address][alice1.Address]
	d2 := clone.Delegations[val1.Address][alice1.Address]
	if d1.AmountUMK != d2.AmountUMK || d1.RewardUMK != d2.RewardUMK || s1.TotalDelegatedUMK != clone.TotalDelegatedUMK {
		t.Fatalf("replay divergence: (%d,%d,%d) vs (%d,%d,%d)",
			d1.AmountUMK, d1.RewardUMK, s1.TotalDelegatedUMK,
			d2.AmountUMK, d2.RewardUMK, clone.TotalDelegatedUMK)
	}
	if d1.AmountUMK <= 1_000_000_000 {
		t.Fatalf("expected compounding over 30 blocks, amount=%d reward=%d", d1.AmountUMK, d1.RewardUMK)
	}
}
