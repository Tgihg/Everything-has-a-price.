// Package keeper 实现 MK 发行、手续费分账与验证者注册逻辑。
// 结构对齐 Cosmos SDK x/mk 模块，未来迁移到真 Cosmos 时此逻辑可直接搬入 keeper。
package keeper

import (
	"errors"
	"math/big"
	"sort"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// BlockReward 返回指定高度的出块奖励（umk），整数精确计算：5 MK × 0.98^era
func BlockReward(height int64) int64 {
	era := height / types.ReductionInterval
	num := new(big.Int).Exp(big.NewInt(types.ReductionNumer), big.NewInt(era), nil)
	den := new(big.Int).Exp(big.NewInt(types.ReductionDenom), big.NewInt(era), nil)
	r := new(big.Int).Mul(big.NewInt(types.InitialRewardUMK), num)
	r.Quo(r, den)
	return r.Int64()
}

// SplitFee 手续费分账：90% 给验证者，10% 销毁。低于最低手续费报错。
func SplitFee(feeUMK int64) (validatorUMK, burnUMK int64, err error) {
	if feeUMK < types.MinFeeUMK {
		return 0, 0, errors.New("fee below minimum 0.01 MK")
	}
	burnUMK = feeUMK * types.FeeBurnPct / 100
	validatorUMK = feeUMK - burnUMK
	return validatorUMK, burnUMK, nil
}

type Validator struct {
	Address  string
	StakeUMK int64
}

type ValidatorSet struct {
	validators map[string]*Validator
}

func NewValidatorSet() *ValidatorSet {
	return &ValidatorSet{validators: map[string]*Validator{}}
}

// Register 注册验证者：质押须 ≥12,000 MK，总数 ≤14
func (vs *ValidatorSet) Register(addr string, stakeUMK int64) error {
	if stakeUMK < types.ValidatorMinStakeUMK {
		return errors.New("stake below minimum 12000 MK")
	}
	if _, exists := vs.validators[addr]; !exists && len(vs.validators) >= types.MaxValidators {
		return errors.New("validator set full (max 14)")
	}
	vs.validators[addr] = &Validator{Address: addr, StakeUMK: stakeUMK}
	return nil
}

func (vs *ValidatorSet) Count() int { return len(vs.validators) }

// Proposer 按高度轮转选出块者（模拟；真链用 CometBFT 加权轮转）
func (vs *ValidatorSet) Proposer(height int64) (string, error) {
	if len(vs.validators) == 0 {
		return "", errors.New("no validators")
	}
	addrs := make([]string, 0, len(vs.validators))
	for a := range vs.validators {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)
	return addrs[height%int64(len(addrs))], nil
}

// SplitFeeDynamic 浮动基础费分账（激活高度后）：基础费部分全额销毁，
// 超出部分为小费，归提块验证者。fee < baseFee 报错。
func SplitFeeDynamic(feeUMK, baseFeeUMK int64) (tipUMK, burnUMK int64, err error) {
	if baseFeeUMK < types.BaseFeeFloorUMK {
		baseFeeUMK = types.BaseFeeFloorUMK
	}
	if feeUMK < baseFeeUMK {
		return 0, 0, errors.New("fee below base fee")
	}
	return feeUMK - baseFeeUMK, baseFeeUMK, nil
}

// NextBaseFee 按本块交易数计算下一块基础费（EIP-1559 式整数运算，
// 确定性、所有节点一致）：交易数高于目标则上调、低于目标则下调，
// 调整量 = baseFee × |txCount-target| / target / 8（即偏离 100% 时
// 调整 12.5%，偏离比例线性缩放）。上调至少 +1 umk（防小额卡死），
// 结果不低于下限。prev <= 0（旧状态无此字段）时从初始值起算。
func NextBaseFee(prevBaseFeeUMK int64, txCount int) int64 {
	base := prevBaseFeeUMK
	if base < types.BaseFeeFloorUMK {
		base = types.BaseFeeFloorUMK
	}
	target := int64(types.FeeTargetTxsPerBlock)
	count := int64(txCount)
	if count == target {
		return base
	}
	// delta = base * |count-target| / target / denom，用 big.Int 防溢出
	diff := count - target
	if diff < 0 {
		diff = -diff
	}
	delta := new(big.Int).Mul(big.NewInt(base), big.NewInt(diff))
	delta.Quo(delta, big.NewInt(target*types.BaseFeeChangeDenom))
	d := delta.Int64()
	if count > target {
		if d < 1 {
			d = 1
		}
		return base + d
	}
	next := base - d
	if next < types.BaseFeeFloorUMK {
		next = types.BaseFeeFloorUMK
	}
	return next
}
