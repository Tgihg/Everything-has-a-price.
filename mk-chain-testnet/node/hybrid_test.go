package node

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// 双签缺一/篡改：交易必须被拒绝
func TestTxHybridSignatureRequired(t *testing.T) {
	_, _, team := testGenesis(t, 1)
	alice, _ := GenerateKey("alice")
	tx, err := SignTx(team, alice.Address, 1_000_000, types.MinFeeUMK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.VerifyBasic(); err != nil {
		t.Fatalf("valid hybrid tx rejected: %v", err)
	}
	clone := func() *Tx { c := *tx; return &c }

	noML := clone()
	noML.MLDSASigHex = ""
	if err := noML.VerifyBasic(); err == nil {
		t.Fatal("tx without mldsa sig accepted")
	}
	noMLPub := clone()
	noMLPub.MLDSAPubKeyHex = ""
	if err := noMLPub.VerifyBasic(); err == nil {
		t.Fatal("tx without mldsa pubkey accepted")
	}
	noEd := clone()
	noEd.SigHex = ""
	if err := noEd.VerifyBasic(); err == nil {
		t.Fatal("tx without ed25519 sig accepted")
	}
	tampered := clone()
	sig, _ := hex.DecodeString(tampered.MLDSASigHex)
	sig[500] ^= 0xff
	tampered.MLDSASigHex = hex.EncodeToString(sig)
	if err := tampered.VerifyBasic(); err == nil {
		t.Fatal("tx with tampered mldsa sig accepted")
	}
	// 质押/退出同样双签
	stake, err := SignStakeTx(team, "team", types.ValidatorMinStakeUMK, types.MinFeeUMK, 0)
	if err != nil {
		t.Fatal(err)
	}
	stake.MLDSASigHex = ""
	if err := stake.VerifyBasic(); err == nil {
		t.Fatal("stake tx without mldsa sig accepted")
	}
	unstake, err := SignUnstakeTx(team, types.MinFeeUMK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unstake.VerifyBasic(); err != nil {
		t.Fatalf("valid unstake rejected: %v", err)
	}
}

// 区块提议与投票双签缺一拒绝
func TestBlockAndVoteHybridRequired(t *testing.T) {
	g, valKeys, _ := testGenesis(t, 4)
	s := GenesisState(g)
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	b := applyTestBlock(t, s, keys) // 高度 1，已双签并应用
	set := GenesisState(g).ValidatorSetFor(1)

	noML := *b
	noML.ProposerMLDSASig = ""
	if err := ValidateBlockStructure(types.ChainID, set, &noML); err == nil {
		t.Fatal("block without proposer mldsa sig accepted")
	}
	tampered := *b
	sig, _ := hex.DecodeString(tampered.ProposerMLDSASig)
	sig[10] ^= 0xff
	tampered.ProposerMLDSASig = hex.EncodeToString(sig)
	if err := ValidateBlockStructure(types.ChainID, set, &tampered); err == nil {
		t.Fatal("block with tampered proposer mldsa sig accepted")
	}

	voter := valKeys[0]
	vote := &Vote{Height: b.Height, BlockHash: b.Hash, Voter: voter.Address,
		PubKeyHex: voter.PubKeyHex, MLDSAPubKeyHex: voter.MLDSAPubHex}
	edSig, mlSig, err := voter.SignHybrid(vote.SignBytes())
	if err != nil {
		t.Fatal(err)
	}
	vote.SigHex, vote.MLDSASigHex = edSig, mlSig
	if err := vote.Verify(set); err != nil {
		t.Fatalf("valid hybrid vote rejected: %v", err)
	}
	noMLVote := *vote
	noMLVote.MLDSASigHex = ""
	if err := noMLVote.Verify(set); err == nil {
		t.Fatal("vote without mldsa sig accepted")
	}
	badVote := *vote
	vsig, _ := hex.DecodeString(badVote.MLDSASigHex)
	vsig[2000] ^= 0xff
	badVote.MLDSASigHex = hex.EncodeToString(vsig)
	if err := badVote.Verify(set); err == nil {
		t.Fatal("vote with tampered mldsa sig accepted")
	}
}

// 旧版仅 Ed25519 密钥文件：明确报错，不静默降级
func TestLoadKeyRejectsLegacyEd25519Only(t *testing.T) {
	k, err := GenerateKey("legacy")
	if err != nil {
		t.Fatal(err)
	}
	legacy := map[string]any{
		"name": "legacy", "address": k.Address,
		"pubkey_hex": k.PubKeyHex, "privkey_hex": k.PrivKeyHex,
	}
	b, _ := json.Marshal(legacy)
	path := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(path); err == nil || !strings.Contains(err.Error(), "ML-DSA") {
		t.Fatalf("legacy key should be rejected with ML-DSA hint, got %v", err)
	}
	// 新版密钥保存/加载往返
	path2 := filepath.Join(t.TempDir(), "hybrid.json")
	if err := k.Save(path2); err != nil {
		t.Fatal(err)
	}
	k2, err := LoadKey(path2)
	if err != nil {
		t.Fatal(err)
	}
	if k2.Address != k.Address || k2.MLDSAPubHex != k.MLDSAPubHex {
		t.Fatal("hybrid key round-trip mismatch")
	}
}
