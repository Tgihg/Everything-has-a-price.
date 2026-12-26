package crypto

import (
	"crypto/ed25519"
	"testing"
)

var benchMsg = []byte("mapk-testnet-1|v2|tx|mapk1from|mapk1to|2500000|10000|0")

func BenchmarkHybridSign(b *testing.B) {
	k, _ := GenerateHybridKey()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k.Sign(benchMsg)
	}
}

func BenchmarkHybridVerify(b *testing.B) {
	k, _ := GenerateHybridKey()
	edSig, mlSig, _ := k.Sign(benchMsg)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		VerifyHybrid(k.EdPub, k.MLPub, benchMsg, edSig, mlSig)
	}
}

func BenchmarkEd25519OnlyVerify(b *testing.B) {
	k, _ := GenerateHybridKey()
	edSig, _, _ := k.Sign(benchMsg)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ed25519.Verify(k.EdPub, benchMsg, edSig)
	}
}
