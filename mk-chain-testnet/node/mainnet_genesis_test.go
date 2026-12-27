package node

import (
	"testing"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// 主网创世参数定版（2026-12-27）：chain_id mapk-mainnet-1 可生成创世，
// 签名域分隔含链ID，测试网签名不能在主网重放。
func TestMainnetGenesisAndCrossChainReplay(t *testing.T) {
	g, _, team := testGenesis(t, 4)
	g.ChainID = types.MainnetChainID
	// 定版参数显式写入创世（与 config/genesis-mainnet.example.json 一致）
	g.UnbondingBlocks = 302400
	g.ValSetDelayBlocks = 10
	g.SlashDoubleSignBps = 500
	g.SlashReporterRewardBps = 1000
	g.DowntimeWindowBlocks = 1000
	g.DowntimeMissThresholdBps = 5000
	g.JailBlocks = 43200
	g.MinDelegationUMK = 1_000_000
	g.DefaultCommissionBps = 1000
	g.MaxCommissionBps = 5000
	g.CommissionDelayBlocks = 100
	if err := g.Validate(); err != nil {
		t.Fatalf("mainnet genesis should validate: %v", err)
	}
	state := GenesisState(g)
	if state.ChainID != types.MainnetChainID {
		t.Fatalf("state chain_id = %q", state.ChainID)
	}
	alice, _ := GenerateKey("alice")

	// 测试网签名的交易拿到主网重放：必须拒绝
	testTx, err := SignTxOnChain(types.ChainID, team, alice.Address, 1_000_000, 10_000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.CheckTxAgainst(testTx); err == nil {
		t.Error("testnet-signed tx must be rejected on mainnet (cross-chain replay)")
	}
	// 无链ID的旧格式交易（按测试网处理）同样拒绝
	legacy := *testTx
	legacy.ChainID = ""
	// 旧格式签名消息与测试网相同，签名本身有效，但链ID不符应拒绝
	if err := state.CheckTxAgainst(&legacy); err == nil {
		t.Error("legacy testnet tx must be rejected on mainnet")
	}
	// 主网签名的交易正常通过
	mainTx, err := SignTxOnChain(types.MainnetChainID, team, alice.Address, 1_000_000, 10_000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.CheckTxAgainst(mainTx); err != nil {
		t.Errorf("mainnet-signed tx should pass: %v", err)
	}
	// 把主网交易链ID改成测试网（签名随之失效）也应拒绝
	forged := *mainTx
	forged.ChainID = types.ChainID
	if err := state.CheckTxAgainst(&forged); err == nil {
		t.Error("tx with swapped chain_id should be rejected")
	}

	// 占位符创世不得启动
	ph, _, _ := testGenesis(t, 4)
	ph.ChainID = types.MainnetChainID
	for addr := range ph.Allocations {
		amt := ph.Allocations[addr]
		delete(ph.Allocations, addr)
		ph.Allocations["REPLACE_WITH_TEAM_ADDRESS"] = amt
		break
	}
	if err := ph.Validate(); err == nil {
		t.Error("placeholder premine address must be rejected")
	}
	ph2, _, _ := testGenesis(t, 4)
	ph2.Validators[0].Address = "REPLACE_WITH_VALIDATOR1_ADDRESS"
	if err := ph2.Validate(); err == nil {
		t.Error("placeholder validator must be rejected")
	}
	// 坏链ID拒绝
	bad, _, _ := testGenesis(t, 1)
	bad.ChainID = "Mapk Mainnet!"
	if err := bad.Validate(); err == nil {
		t.Error("invalid chain_id must be rejected")
	}
}

// 主网创世文件本身必须能通过校验（预挖+验证者质押合计1000万）
func TestMainnetGenesisFileValid(t *testing.T) {
	g, err := LoadGenesis("../config/genesis-mainnet.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	if g.ChainID != "mapk-mainnet-1" || len(g.Validators) != 4 {
		t.Fatalf("bad mainnet genesis: chain=%s validators=%d", g.ChainID, len(g.Validators))
	}
}
