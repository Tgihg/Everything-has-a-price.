package crypto

import (
	"bytes"
	"testing"
)

func TestHybridSignVerifyRoundTrip(t *testing.T) {
	k, err := GenerateHybridKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(k.MLPub) != MLDSAPublicKeySize {
		t.Fatalf("mldsa pubkey size %d want %d", len(k.MLPub), MLDSAPublicKeySize)
	}
	msg := []byte("mapk-testnet-1|v2|tx|hello")
	edSig, mlSig, err := k.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(mlSig) != MLDSASignatureSize {
		t.Fatalf("mldsa sig size %d want %d", len(mlSig), MLDSASignatureSize)
	}
	if !VerifyHybrid(k.EdPub, k.MLPub, msg, edSig, mlSig) {
		t.Fatal("hybrid verify failed")
	}
	// 缺一拒绝
	if VerifyHybrid(k.EdPub, k.MLPub, msg, edSig, nil) {
		t.Fatal("missing mldsa sig accepted")
	}
	if VerifyHybrid(k.EdPub, k.MLPub, msg, nil, mlSig) {
		t.Fatal("missing ed25519 sig accepted")
	}
	if VerifyHybrid(k.EdPub, nil, msg, edSig, mlSig) {
		t.Fatal("missing mldsa pubkey accepted")
	}
	// 篡改拒绝
	bad := bytes.Clone(mlSig)
	bad[100] ^= 0xff
	if VerifyHybrid(k.EdPub, k.MLPub, msg, edSig, bad) {
		t.Fatal("tampered mldsa sig accepted")
	}
	badEd := bytes.Clone(edSig)
	badEd[0] ^= 0xff
	if VerifyHybrid(k.EdPub, k.MLPub, msg, badEd, mlSig) {
		t.Fatal("tampered ed25519 sig accepted")
	}
	// 换消息拒绝
	if VerifyHybrid(k.EdPub, k.MLPub, []byte("other"), edSig, mlSig) {
		t.Fatal("sig accepted for different message")
	}
}

func TestHybridKeyFromSeedsDeterministicAddress(t *testing.T) {
	edSeed := bytes.Repeat([]byte{1}, 32)
	mlSeed := bytes.Repeat([]byte{2}, 32)
	k1, err := HybridKeyFromSeeds(edSeed, mlSeed, nil)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := HybridKeyFromSeeds(edSeed, mlSeed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if k1.Address() != k2.Address() || !bytes.Equal(k1.MLPub, k2.MLPub) {
		t.Fatal("same seeds must derive same hybrid key/address")
	}
	if len(k1.Address()) != 45 { // mapk1 + 40 hex
		t.Fatalf("address format %s", k1.Address())
	}
	// 只换 ML-DSA 种子，地址必须变（地址绑定两把公钥）
	k3, err := HybridKeyFromSeeds(edSeed, bytes.Repeat([]byte{3}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	if k3.Address() == k1.Address() {
		t.Fatal("address must change when mldsa key changes")
	}
}
