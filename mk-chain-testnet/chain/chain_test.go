package chain

import (
	"testing"

	"github.com/mapk/mapk-chain/x/mk/types"
)

func TestGenesisAndTransfer(t *testing.T) {
	c := NewChain()
	c.InitGenesis("team", "airdrop", "liquidity")
	if c.Balances["team"] != types.PremineTeamUMK {
		t.Error("团队预挖应为 500 万 MK")
	}
	if err := c.Validators.Register("val1", types.ValidatorMinStakeUMK); err != nil {
		t.Fatal(err)
	}
	// 团队转 1 MK，手续费 0.1 MK：0.09 给验证者，0.01 销毁
	if err := c.Transfer("team", "alice", 1_000_000, 100_000); err != nil {
		t.Fatal(err)
	}
	if c.Balances["alice"] != 1_000_000 || c.Balances["val1"] != 90_000 || c.TotalBurnedUMK != 10_000 {
		t.Errorf("转账/分账错误: alice=%d val=%d burned=%d", c.Balances["alice"], c.Balances["val1"], c.TotalBurnedUMK)
	}
	_, reward, err := c.ProduceBlock()
	if err != nil || reward != 5_000_000 {
		t.Errorf("首块奖励应为 5 MK: reward=%d err=%v", reward, err)
	}
}
