package node

// P2P 传输加密：双签握手认证之上加加密通道。
// 流程：双方在 challenge 中带临时 X25519 公钥；hello 双签覆盖
// challenge nonce + 双方临时公钥（防中间人替换密钥交换公钥）。
// 共享秘密经 HKDF-SHA256 按方向派生两把 AES-256-GCM 会话密钥；
// 认证通过后的所有消息加密+认证，帧内带单调序号防重放。
// 明文旧节点（challenge 无临时公钥 / 认证后发业务消息）直接断开，不兼容。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const encFramePrefix = "enc1:"

// hkdfSHA256 标准 HKDF（RFC 5869）extract+expand，Go 1.23 标准库无 crypto/hkdf 故手写
func hkdfSHA256(secret, salt, info []byte, length int) []byte {
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}
	extract := hmac.New(sha256.New, salt)
	extract.Write(secret)
	prk := extract.Sum(nil)
	var out, t []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(t)
		mac.Write(info)
		mac.Write([]byte{counter})
		t = mac.Sum(nil)
		out = append(out, t...)
	}
	return out[:length]
}

func newEphemeralKey() (*ecdh.PrivateKey, string, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	return priv, hex.EncodeToString(priv.PublicKey().Bytes()), nil
}

// deriveSessionKeys 由临时 X25519 共享秘密派生方向性会话密钥。
// info 含链ID与双方临时公钥（发送方在前），两端各自算出互为镜像的收发密钥。
func deriveSessionKeys(chainID string, myPriv *ecdh.PrivateKey, myEphHex, peerEphHex string) (sendAEAD, recvAEAD cipher.AEAD, err error) {
	peerPubBytes, err := hex.DecodeString(peerEphHex)
	if err != nil || len(peerPubBytes) != 32 {
		return nil, nil, errors.New("bad peer ephemeral x25519 pubkey")
	}
	peerPub, err := ecdh.X25519().NewPublicKey(peerPubBytes)
	if err != nil {
		return nil, nil, err
	}
	shared, err := myPriv.ECDH(peerPub)
	if err != nil {
		return nil, nil, err
	}
	salt := sha256.Sum256([]byte("mapk-p2p-v3|" + EffectiveChainID(chainID)))
	mkAEAD := func(senderEph, receiverEph string) (cipher.AEAD, error) {
		info := []byte(fmt.Sprintf("mapk-p2p-v3|%s|%s|%s", EffectiveChainID(chainID), senderEph, receiverEph))
		key := hkdfSHA256(shared, salt[:], info, 32)
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		return cipher.NewGCM(block)
	}
	if sendAEAD, err = mkAEAD(myEphHex, peerEphHex); err != nil {
		return nil, nil, err
	}
	if recvAEAD, err = mkAEAD(peerEphHex, myEphHex); err != nil {
		return nil, nil, err
	}
	return sendAEAD, recvAEAD, nil
}

type encPayload struct {
	Seq int64        `json:"seq"`
	Env *msgEnvelope `json:"env"`
}

func seqNonce(seq int64) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[4:], uint64(seq))
	return nonce
}

// sealFrame 加密一帧：enc1: + base64(nonce||ciphertext)，序号作 nonce 与 AAD 绑定
func sealFrame(aead cipher.AEAD, aad []byte, seq int64, env *msgEnvelope) ([]byte, error) {
	plain, err := json.Marshal(encPayload{Seq: seq, Env: env})
	if err != nil {
		return nil, err
	}
	nonce := seqNonce(seq)
	ct := aead.Seal(nil, nonce, plain, append(append([]byte{}, aad...), nonce...))
	frame := append(append([]byte{}, nonce...), ct...)
	return []byte(encFramePrefix + base64.StdEncoding.EncodeToString(frame)), nil
}

// openFrame 解密一帧并校验序号单调递增（防重放）；篡改/重放返回错误，调用方断开
func openFrame(aead cipher.AEAD, aad []byte, line []byte, lastSeq int64) (*msgEnvelope, int64, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(line[len(encFramePrefix):])))
	if err != nil || len(raw) < 12 {
		return nil, 0, errors.New("bad encrypted frame encoding")
	}
	nonce, ct := raw[:12], raw[12:]
	plain, err := aead.Open(nil, nonce, ct, append(append([]byte{}, aad...), nonce...))
	if err != nil {
		return nil, 0, errors.New("encrypted frame authentication failed (tampered or wrong key)")
	}
	var payload encPayload
	if err := json.Unmarshal(plain, &payload); err != nil || payload.Env == nil {
		return nil, 0, errors.New("bad encrypted frame payload")
	}
	if payload.Seq <= lastSeq {
		return nil, 0, fmt.Errorf("replayed frame seq %d <= last %d", payload.Seq, lastSeq)
	}
	if binary.BigEndian.Uint64(nonce[4:]) != uint64(payload.Seq) {
		return nil, 0, errors.New("frame seq/nonce mismatch")
	}
	return payload.Env, payload.Seq, nil
}
