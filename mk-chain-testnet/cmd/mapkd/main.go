// mapkd — MAPK Mainnet Public Chain 节点入口（模拟链版）
// 用法: mapkd init | mapkd run [blocks] [fast]
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/mapk/mapk-chain/chain"
	"github.com/mapk/mapk-chain/x/mk/types"
)

func main() {
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "init":
		genesis := map[string]any{
			"chain_name": types.ChainName, "chain_id": types.ChainID,
			"block_time_seconds": types.BlockTimeSeconds,
			"initial_reward_mk":  5, "reduction_interval_blocks": types.ReductionInterval,
			"reduction_factor": 0.98, "max_supply": "none",
			"validator_min_stake_mk": 12000, "max_validators": types.MaxValidators,
			"premine_mk": map[string]int{"team": 5000000, "airdrop": 2500000, "liquidity": 2500000},
			"fee":        map[string]any{"min_mk": 0.01, "validator_pct": 90, "burn_pct": 10},
			"signature":  "Ed25519 + ML-DSA-65 hybrid (ML-DSA TODO)",
		}
		b, _ := json.MarshalIndent(genesis, "", "  ")
		os.MkdirAll("config", 0o755)
		os.WriteFile("config/genesis.json", b, 0o644)
		fmt.Println(string(b))
		fmt.Println("创世配置已写入 config/genesis.json")
	case "run":
		blocks := 5
		if len(os.Args) > 2 {
			blocks, _ = strconv.Atoi(os.Args[2])
		}
		interval := time.Duration(types.BlockTimeSeconds) * time.Second
		if len(os.Args) > 3 && os.Args[3] == "fast" {
			interval = 0
		}
		c := chain.NewChain()
		c.InitGenesis("mapk1team", "mapk1airdrop", "mapk1liquidity")
		// 演示：注册 3 个验证者（质押达标）
		for _, v := range []string{"mapk1val1", "mapk1val2", "mapk1val3"} {
			if err := c.Validators.Register(v, types.ValidatorMinStakeUMK); err != nil {
				fmt.Println("验证者注册失败:", err)
				os.Exit(1)
			}
		}
		fmt.Printf("%s 测试网模拟启动：2 秒/块，验证者 %d 个\n", types.ChainName, c.Validators.Count())
		c.Run(blocks, interval)
	default:
		fmt.Println("用法: mapkd init | mapkd run [blocks] [fast]")
	}
}
