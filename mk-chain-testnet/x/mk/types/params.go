// Package types 定义 MAPK Mainnet Public Chain 的定版经济参数。
// 参数来源：2026-12-26 与 Liu 定版，不要擅自修改。
package types

const (
	ChainName = "MAPK Mainnet Public Chain"
	// ChainID 测试网链ID（默认）。主网创世用 MainnetChainID；
	// 签名域分隔包含链ID，测试网签名不能在主网重放，反之亦然。
	ChainID        = "mapk-testnet-1"
	MainnetChainID = "mapk-mainnet-1"
	Denom          = "umk" // 1 MK = 1,000,000 umk
	Decimals       = 6

	BlockTimeSeconds  = 2
	InitialRewardUMK  = 5_000_000  // 每块 5 MK
	ReductionInterval = 10_000_000 // 每 1000 万块减产
	ReductionNumer    = 98         // ×0.98
	ReductionDenom    = 100
	// 无总量上限：只要出块就发放

	ValidatorMinStakeUMK = 12_000_000_000 // 12,000 MK
	MaxValidators        = 105

	PremineTeamUMK      = 5_000_000_000_000 // 500 万 MK
	PremineAirdropUMK   = 2_500_000_000_000 // 250 万 MK
	PremineLiquidityUMK = 2_500_000_000_000 // 250 万 MK

	MinFeeUMK       = 10_000 // 0.01 MK
	FeeValidatorPct = 90
	FeeBurnPct      = 10
)
