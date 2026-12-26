// Package crypto 预留抗量子混合签名接口：Ed25519 + ML-DSA(Dilithium)。
// 现状：Ed25519 已实现；ML-DSA 为接口预留（TODO 接入 circl 或 liboqs 绑定），
// 未接入前 HybridSigner 只校验 Ed25519 并明确标记 QuantumReady()=false。
package crypto

import (
	"crypto/ed25519"
	"errors"
)

type Signer interface {
	Sign(msg []byte) ([]byte, error)
	Verify(msg, sig []byte) bool
	QuantumReady() bool
}

type Ed25519Signer struct {
	Pub  ed25519.PublicKey
	Priv ed25519.PrivateKey
}

func NewEd25519Signer() (*Ed25519Signer, error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	return &Ed25519Signer{Pub: pub, Priv: priv}, nil
}

func (s *Ed25519Signer) Sign(msg []byte) ([]byte, error) { return ed25519.Sign(s.Priv, msg), nil }
func (s *Ed25519Signer) Verify(msg, sig []byte) bool     { return ed25519.Verify(s.Pub, msg, sig) }
func (s *Ed25519Signer) QuantumReady() bool              { return false }

// MLDSASigner 后量子签名接口预留，尚未实现
type MLDSASigner interface {
	Signer
	Algorithm() string // 应返回 "ML-DSA-65"
}

var ErrMLDSANotImplemented = errors.New("ML-DSA (Dilithium) not yet implemented: TODO integrate circl/liboqs")

// HybridSigner 双签：两者都必须通过。ML-DSA 未接入时 QuantumReady=false。
type HybridSigner struct {
	Classical Signer
	Quantum   MLDSASigner // 可为 nil（未接入）
}

func (h *HybridSigner) QuantumReady() bool { return h.Quantum != nil && h.Quantum.QuantumReady() }
