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
	MaxValidators        = 14

	PremineTeamUMK      = 5_000_000_000_000 // 500 万 MK
	PremineAirdropUMK   = 2_500_000_000_000 // 250 万 MK
	PremineLiquidityUMK = 2_500_000_000_000 // 250 万 MK

	MinFeeUMK       = 10_000 // 0.01 MK（浮动基础费激活前的最低手续费）
	FeeValidatorPct = 90
	FeeBurnPct      = 10

	// ---- 浮动基础费（EIP-1559 式，Liu 2026-12-30 批准）----
	// 激活高度前维持旧规则（最低 0.01 MK，90% 提块者/10% 销毁）；
	// 自 FeeUpgradeHeight 块起：交易 fee 须 >= 当块基础费，基础费部分
	// 全额销毁，超出部分（小费）给提块验证者。基础费按上块交易数
	// 相对目标值的偏离比例调整，每块最多 ±12.5%，不低于下限。
	// 全部节点须在激活高度前升级到含本规则的版本，否则激活后分叉。
	FeeUpgradeHeight     = 40_000
	BaseFeeInitialUMK    = 100_000 // 0.1 MK，激活块的基础费
	BaseFeeFloorUMK      = 100_000 // 0.1 MK，基础费下限
	FeeTargetTxsPerBlock = 50      // 每块目标交易数
	BaseFeeChangeDenom   = 8       // 每块最大调整幅度 1/8 = 12.5%
)
