// Package node 实现多节点测试网：TCP P2P、轮流提议 + 2/3 投票确认（简化 BFT）、
// Ed25519 签名转账、mempool、区块同步与本地持久化。
// 这是测试网实现，未经审计，不可直接上主网。ML-DSA 抗量子签名尚未接入（见 crypto 包）。
package node

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"

	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

// ---------- 密钥与地址 ----------

// AddressFromPubKey 由 Ed25519 公钥派生地址：mapk1 + sha256(pubkey) 前 20 字节 hex
func AddressFromPubKey(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return "mapk1" + hex.EncodeToString(h[:20])
}

type KeyFile struct {
	Name       string `json:"name"`
	Address    string `json:"address"`
	PubKeyHex  string `json:"pubkey_hex"`
	PrivKeyHex string `json:"privkey_hex"` // 测试网密钥文件，勿用于主网资产
}

func GenerateKey(name string) (*KeyFile, error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	return &KeyFile{
		Name:       name,
		Address:    AddressFromPubKey(pub),
		PubKeyHex:  hex.EncodeToString(pub),
		PrivKeyHex: hex.EncodeToString(priv),
	}, nil
}

func (k *KeyFile) Save(path string) error {
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func LoadKey(path string) (*KeyFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var k KeyFile
	if err := json.Unmarshal(b, &k); err != nil {
		return nil, err
	}
	pub, err := k.PubKey()
	if err != nil {
		return nil, err
	}
	if AddressFromPubKey(pub) != k.Address {
		return nil, errors.New("key file address does not match pubkey")
	}
	return &k, nil
}

func (k *KeyFile) PubKey() (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(k.PubKeyHex)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("invalid pubkey in key file")
	}
	return ed25519.PublicKey(b), nil
}

func (k *KeyFile) PrivKey() (ed25519.PrivateKey, error) {
	b, err := hex.DecodeString(k.PrivKeyHex)
	if err != nil || len(b) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid privkey in key file")
	}
	return ed25519.PrivateKey(b), nil
}

// ---------- 创世 ----------

type GenesisValidator struct {
	Name      string `json:"name"`
	Address   string `json:"address"`
	PubKeyHex string `json:"pubkey_hex"`
	StakeUMK  int64  `json:"stake_umk"`
}

type Genesis struct {
	ChainID     string             `json:"chain_id"`
	ChainName   string             `json:"chain_name"`
	Validators  []GenesisValidator `json:"validators"`
	Allocations map[string]int64   `json:"allocations_umk"` // 预挖分配，总额须 = 1000 万 MK
}

func (g *Genesis) Validate() error {
	if g.ChainID != types.ChainID {
		return fmt.Errorf("chain_id must be %s", types.ChainID)
	}
	if len(g.Validators) == 0 || len(g.Validators) > types.MaxValidators {
		return fmt.Errorf("validator count must be 1..%d", types.MaxValidators)
	}
	seen := map[string]bool{}
	for _, v := range g.Validators {
		if v.StakeUMK < types.ValidatorMinStakeUMK {
			return fmt.Errorf("validator %s stake below 12000 MK", v.Name)
		}
		pub, err := hex.DecodeString(v.PubKeyHex)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return fmt.Errorf("validator %s bad pubkey", v.Name)
		}
		if AddressFromPubKey(ed25519.PublicKey(pub)) != v.Address {
			return fmt.Errorf("validator %s address/pubkey mismatch", v.Name)
		}
		if seen[v.Address] {
			return fmt.Errorf("duplicate validator %s", v.Address)
		}
		seen[v.Address] = true
	}
	var total int64
	for addr, amt := range g.Allocations {
		if amt < 0 {
			return fmt.Errorf("negative allocation for %s", addr)
		}
		total += amt
	}
	var want int64 = types.PremineTeamUMK + types.PremineAirdropUMK + types.PremineLiquidityUMK
	if total != want {
		return fmt.Errorf("premine allocations total %d umk, want %d (10,000,000 MK)", total, want)
	}
	return nil
}

// SortedValidators 验证者按地址排序，保证所有节点提议者轮转一致
func (g *Genesis) SortedValidators() []GenesisValidator {
	vs := make([]GenesisValidator, len(g.Validators))
	copy(vs, g.Validators)
	sort.Slice(vs, func(i, j int) bool { return vs[i].Address < vs[j].Address })
	return vs
}

// ProposerFor 返回某高度某轮次的提议者（轮次用于提议者掉线时换人）
func (g *Genesis) ProposerFor(height int64, round int64) GenesisValidator {
	vs := g.SortedValidators()
	n := int64(len(vs))
	return vs[((height+round)%n+n)%n]
}

func (g *Genesis) IsValidator(addr string) bool {
	for _, v := range g.Validators {
		if v.Address == addr {
			return true
		}
	}
	return false
}

// QuorumNeeded 2/3 以上投票才确认：votes*3 > total*2
func QuorumReached(votes, total int) bool {
	return total > 0 && votes*3 > total*2
}

func LoadGenesis(path string) (*Genesis, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var g Genesis
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, err
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return &g, nil
}

func (g *Genesis) Save(path string) error {
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// ---------- 交易 ----------

type Tx struct {
	From      string `json:"from"`
	To        string `json:"to"`
	AmountUMK int64  `json:"amount_umk"`
	FeeUMK    int64  `json:"fee_umk"`
	Nonce     int64  `json:"nonce"`
	PubKeyHex string `json:"pubkey_hex"`
	SigHex    string `json:"sig_hex"`
}

func (tx *Tx) SignBytes() []byte {
	return []byte(fmt.Sprintf("%s|tx|%s|%s|%d|%d|%d",
		types.ChainID, tx.From, tx.To, tx.AmountUMK, tx.FeeUMK, tx.Nonce))
}

func (tx *Tx) ID() string {
	h := sha256.Sum256(append(tx.SignBytes(), []byte(tx.SigHex)...))
	return hex.EncodeToString(h[:])
}

func SignTx(key *KeyFile, to string, amountUMK, feeUMK, nonce int64) (*Tx, error) {
	priv, err := key.PrivKey()
	if err != nil {
		return nil, err
	}
	tx := &Tx{From: key.Address, To: to, AmountUMK: amountUMK, FeeUMK: feeUMK, Nonce: nonce, PubKeyHex: key.PubKeyHex}
	tx.SigHex = hex.EncodeToString(ed25519.Sign(priv, tx.SignBytes()))
	return tx, nil
}

// VerifyBasic 校验签名、地址与公钥对应、金额与最低手续费（不查状态）
func (tx *Tx) VerifyBasic() error {
	if tx.AmountUMK <= 0 {
		return errors.New("amount must be > 0")
	}
	if tx.FeeUMK < types.MinFeeUMK {
		return errors.New("fee below minimum 0.01 MK")
	}
	if tx.Nonce < 0 || tx.To == "" {
		return errors.New("bad nonce or recipient")
	}
	pub, err := hex.DecodeString(tx.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("bad pubkey")
	}
	if AddressFromPubKey(ed25519.PublicKey(pub)) != tx.From {
		return errors.New("from address does not match pubkey")
	}
	sig, err := hex.DecodeString(tx.SigHex)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), tx.SignBytes(), sig) {
		return errors.New("bad signature")
	}
	return nil
}

// ---------- 区块与投票 ----------

type Block struct {
	Height      int64  `json:"height"`
	Round       int64  `json:"round"`
	PrevHash    string `json:"prev_hash"`
	Timestamp   int64  `json:"timestamp_unix"`
	Proposer    string `json:"proposer"`
	RewardUMK   int64  `json:"reward_umk"`
	Txs         []*Tx  `json:"txs"`
	Hash        string `json:"hash"`
	ProposerSig string `json:"proposer_sig_hex"`
}

func (b *Block) ComputeHash() string {
	txIDs := make([]string, len(b.Txs))
	for i, tx := range b.Txs {
		txIDs[i] = tx.ID()
	}
	payload, _ := json.Marshal(struct {
		Height    int64
		Round     int64
		PrevHash  string
		Timestamp int64
		Proposer  string
		RewardUMK int64
		TxIDs     []string
	}{b.Height, b.Round, b.PrevHash, b.Timestamp, b.Proposer, b.RewardUMK, txIDs})
	h := sha256.Sum256(payload)
	return hex.EncodeToString(h[:])
}

func (b *Block) SignBytes() []byte {
	return []byte(fmt.Sprintf("%s|block|%d|%s", types.ChainID, b.Height, b.Hash))
}

type Vote struct {
	Height    int64  `json:"height"`
	BlockHash string `json:"block_hash"`
	Voter     string `json:"voter"`
	PubKeyHex string `json:"pubkey_hex"`
	SigHex    string `json:"sig_hex"`
}

func (v *Vote) SignBytes() []byte {
	return []byte(fmt.Sprintf("%s|vote|%d|%s", types.ChainID, v.Height, v.BlockHash))
}

func (v *Vote) Verify(g *Genesis) error {
	if !g.IsValidator(v.Voter) {
		return errors.New("voter is not a validator")
	}
	pub, err := hex.DecodeString(v.PubKeyHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("bad voter pubkey")
	}
	if AddressFromPubKey(ed25519.PublicKey(pub)) != v.Voter {
		return errors.New("voter address/pubkey mismatch")
	}
	sig, err := hex.DecodeString(v.SigHex)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), v.SignBytes(), sig) {
		return errors.New("bad vote signature")
	}
	return nil
}

type CommittedBlock struct {
	Block *Block  `json:"block"`
	Votes []*Vote `json:"votes"`
}

// ValidateBlockStructure 校验提议者、奖励、哈希与提议者签名（不查状态）
func ValidateBlockStructure(g *Genesis, b *Block) error {
	if b.Height <= 0 {
		return errors.New("bad height")
	}
	proposer := g.ProposerFor(b.Height, b.Round)
	if b.Proposer != proposer.Address {
		return fmt.Errorf("wrong proposer for height %d round %d", b.Height, b.Round)
	}
	if b.RewardUMK != keeper.BlockReward(b.Height) {
		return errors.New("wrong block reward")
	}
	if b.ComputeHash() != b.Hash {
		return errors.New("block hash mismatch")
	}
	pub, err := hex.DecodeString(proposer.PubKeyHex)
	if err != nil {
		return err
	}
	sig, err := hex.DecodeString(b.ProposerSig)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), b.SignBytes(), sig) {
		return errors.New("bad proposer signature")
	}
	for _, tx := range b.Txs {
		if err := tx.VerifyBasic(); err != nil {
			return fmt.Errorf("tx %s: %w", tx.ID()[:8], err)
		}
	}
	return nil
}

// ValidateVotes 校验投票集合达到 2/3 以上且无重复投票者
func ValidateVotes(g *Genesis, b *Block, votes []*Vote) error {
	seen := map[string]bool{}
	for _, v := range votes {
		if v.Height != b.Height || v.BlockHash != b.Hash {
			return errors.New("vote does not match block")
		}
		if seen[v.Voter] {
			return errors.New("duplicate vote")
		}
		seen[v.Voter] = true
		if err := v.Verify(g); err != nil {
			return err
		}
	}
	if !QuorumReached(len(votes), len(g.Validators)) {
		return fmt.Errorf("votes %d/%d below 2/3 quorum", len(votes), len(g.Validators))
	}
	return nil
}
