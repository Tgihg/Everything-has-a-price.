// Package crypto 实现抗量子混合签名：Ed25519 + ML-DSA-44（NIST FIPS 204）双签。
//
// 设计：量子威胁主要在签名（Shor 算法可破解椭圆曲线签名）。双签要求两把
// 签名都验过才接受——即使将来 Ed25519 被量子计算机攻破，攻击者仍需伪造
// ML-DSA 签名；反之 ML-DSA 若被发现缺陷，Ed25519 仍保底。
// ML-DSA 实现用 Cloudflare circl（sign/mldsa/mldsa44），不自研格密码。
// 参数集 ML-DSA-44：公钥 1312 字节、签名 2420 字节、种子 32 字节，
// 在三个参数集中体积最小，适合链上每笔交易/投票携带。
package crypto

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
)

const (
	MLDSAPublicKeySize = mldsa44.PublicKeySize // 1312
	MLDSASignatureSize = mldsa44.SignatureSize // 2420
	MLDSASeedSize      = mldsa44.SeedSize      // 32
)

// HybridKey 一把混合密钥：Ed25519 密钥对 + ML-DSA-44 密钥对（由 32 字节种子派生）
type HybridKey struct {
	EdPub  ed25519.PublicKey
	EdPriv ed25519.PrivateKey
	MLPub  []byte // 1312 字节
	MLSeed [MLDSASeedSize]byte
	mlPriv *mldsa44.PrivateKey
}

// GenerateHybridKey 随机生成混合密钥
func GenerateHybridKey() (*HybridKey, error) {
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	var seed [MLDSASeedSize]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, err
	}
	return HybridKeyFromSeeds(edPriv.Seed(), seed[:], edPub)
}

// HybridKeyFromSeeds 由 Ed25519 种子（32B）+ ML-DSA 种子（32B）恢复混合密钥。
// edPub 可为 nil（由种子派生）。
func HybridKeyFromSeeds(edSeed, mlSeed []byte, edPub ed25519.PublicKey) (*HybridKey, error) {
	if len(edSeed) != ed25519.SeedSize {
		return nil, errors.New("ed25519 seed must be 32 bytes")
	}
	if len(mlSeed) != MLDSASeedSize {
		return nil, errors.New("ml-dsa seed must be 32 bytes")
	}
	edPriv := ed25519.NewKeyFromSeed(edSeed)
	if edPub == nil {
		edPub = edPriv.Public().(ed25519.PublicKey)
	}
	var seed [MLDSASeedSize]byte
	copy(seed[:], mlSeed)
	mlPub, mlPriv := mldsa44.NewKeyFromSeed(&seed)
	return &HybridKey{
		EdPub: edPub, EdPriv: edPriv,
		MLPub: mlPub.Bytes(), MLSeed: seed, mlPriv: mlPriv,
	}, nil
}

// Address 混合地址：mapk1 + hex(sha256(edPub || mlPub)[:20])，格式与旧版一致
func Address(edPub, mlPub []byte) string {
	h := sha256.New()
	h.Write(edPub)
	h.Write(mlPub)
	return "mapk1" + hex.EncodeToString(h.Sum(nil)[:20])
}

func (k *HybridKey) Address() string { return Address(k.EdPub, k.MLPub) }

// Sign 双签：返回 Ed25519 签名（64B）与 ML-DSA-44 签名（2420B）
func (k *HybridKey) Sign(msg []byte) (edSig, mlSig []byte, err error) {
	edSig = ed25519.Sign(k.EdPriv, msg)
	mlSig = make([]byte, MLDSASignatureSize)
	if err := mldsa44.SignTo(k.mlPriv, msg, nil, false, mlSig); err != nil {
		return nil, nil, err
	}
	return edSig, mlSig, nil
}

// VerifyHybrid 双签验证：两把公钥、两个签名缺一不可，任一验不过即拒绝。
func VerifyHybrid(edPub, mlPub, msg, edSig, mlSig []byte) bool {
	if len(edPub) != ed25519.PublicKeySize || len(mlPub) != MLDSAPublicKeySize {
		return false
	}
	if len(edSig) != ed25519.SignatureSize || len(mlSig) != MLDSASignatureSize {
		return false
	}
	if !ed25519.Verify(ed25519.PublicKey(edPub), msg, edSig) {
		return false
	}
	var pk mldsa44.PublicKey
	if err := pk.UnmarshalBinary(mlPub); err != nil {
		return false
	}
	return mldsa44.Verify(&pk, msg, nil, mlSig)
}

// MLDSAVerify 单独验证 ML-DSA-44 签名（测试/互验用）
func MLDSAVerify(mlPub, msg, mlSig []byte) bool {
	if len(mlPub) != MLDSAPublicKeySize || len(mlSig) != MLDSASignatureSize {
		return false
	}
	var pk mldsa44.PublicKey
	if err := pk.UnmarshalBinary(mlPub); err != nil {
		return false
	}
	return mldsa44.Verify(&pk, msg, nil, mlSig)
}
