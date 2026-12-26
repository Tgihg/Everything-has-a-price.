// Package chain 是独立模拟链核心：账户、创世预挖、转账+手续费、出块发奖。
// 注意：这是单机模拟，不是完整公链——无 P2P 网络、无 BFT 共识、无状态同步。
// 真链路线：Cosmos SDK + CometBFT，本包逻辑届时迁入 x/mk 与 bank/staking 模块。
package chain

import (
	"errors"
	"fmt"
	"time"

	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

type Chain struct {
	Height         int64
	Balances       map[string]int64 // umk
	Validators     *keeper.ValidatorSet
	TotalBurnedUMK int64
	TotalIssuedUMK int64 // 含预挖
}

func NewChain() *Chain {
	return &Chain{Balances: map[string]int64{}, Validators: keeper.NewValidatorSet()}
}

// InitGenesis 创世预挖：团队 500 万 / 空投 250 万 / 流动性 250 万 MK
func (c *Chain) InitGenesis(teamAddr, airdropAddr, liquidityAddr string) {
	c.Balances[teamAddr] += types.PremineTeamUMK
	c.Balances[airdropAddr] += types.PremineAirdropUMK
	c.Balances[liquidityAddr] += types.PremineLiquidityUMK
	c.TotalIssuedUMK += types.PremineTeamUMK + types.PremineAirdropUMK + types.PremineLiquidityUMK
}

// Transfer 转账并收手续费：90% 给当前出块验证者，10% 销毁
func (c *Chain) Transfer(from, to string, amountUMK, feeUMK int64) error {
	valFee, burn, err := keeper.SplitFee(feeUMK)
	if err != nil {
		return err
	}
	if c.Balances[from] < amountUMK+feeUMK {
		return errors.New("insufficient balance")
	}
	proposer, err := c.Validators.Proposer(c.Height)
	if err != nil {
		return err
	}
	c.Balances[from] -= amountUMK + feeUMK
	c.Balances[to] += amountUMK
	c.Balances[proposer] += valFee
	c.TotalBurnedUMK += burn
	return nil
}

// ProduceBlock 出一个块：给提议者发奖励，高度+1
func (c *Chain) ProduceBlock() (proposer string, rewardUMK int64, err error) {
	proposer, err = c.Validators.Proposer(c.Height)
	if err != nil {
		return "", 0, err
	}
	rewardUMK = keeper.BlockReward(c.Height)
	c.Balances[proposer] += rewardUMK
	c.TotalIssuedUMK += rewardUMK
	c.Height++
	return proposer, rewardUMK, nil
}

// Run 按 2 秒一块运行 n 个块（interval 可调小做演示）
func (c *Chain) Run(n int, interval time.Duration) {
	for i := 0; i < n; i++ {
		p, r, err := c.ProduceBlock()
		if err != nil {
			fmt.Println("出块失败:", err)
			return
		}
		fmt.Printf("区块 #%d 提议者=%s 奖励=%.6f MK 累计发行=%.6f MK 已销毁=%.6f MK\n",
			c.Height-1, p, float64(r)/1e6, float64(c.TotalIssuedUMK)/1e6, float64(c.TotalBurnedUMK)/1e6)
		if interval > 0 {
			time.Sleep(interval)
		}
	}
}
