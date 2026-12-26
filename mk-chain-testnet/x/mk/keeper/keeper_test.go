package keeper

import (
	"fmt"
	"testing"

	"github.com/mapk/mapk-chain/x/mk/types"
)

func TestBlockRewardCurve(t *testing.T) {
	cases := []struct {
		height int64
		want   int64 // umk
	}{
		{0, 5_000_000},          // 5 MK
		{9_999_999, 5_000_000},  // 第 9999999 块仍 5 MK
		{10_000_000, 4_900_000}, // 第 10000000 块 4.9 MK
		{19_999_999, 4_900_000},
		{20_000_000, 4_802_000}, // 4.802 MK
	}
	for _, tc := range cases {
		if got := BlockReward(tc.height); got != tc.want {
			t.Errorf("height %d: got %d umk, want %d", tc.height, got, tc.want)
		}
	}
	if BlockReward(1_000_000_000) <= 0 {
		t.Error("无上限发行：远期奖励不应为 0")
	}
}

func TestValidatorMinStake(t *testing.T) {
	vs := NewValidatorSet()
	if err := vs.Register("mapk1low", types.ValidatorMinStakeUMK-1); err == nil {
		t.Error("质押低于 12000 MK 应被拒绝")
	}
	if err := vs.Register("mapk1ok", types.ValidatorMinStakeUMK); err != nil {
		t.Errorf("质押达标应成功: %v", err)
	}
}

func TestValidatorCap(t *testing.T) {
	vs := NewValidatorSet()
	for i := 0; i < types.MaxValidators; i++ {
		if err := vs.Register(fmt.Sprintf("mapk1val%d", i), types.ValidatorMinStakeUMK); err != nil {
			t.Fatalf("第 %d 个验证者注册失败: %v", i, err)
		}
	}
	if err := vs.Register("mapk1extra", types.ValidatorMinStakeUMK); err == nil {
		t.Error("超过 105 个验证者应被拒绝")
	}
}

func TestFeeSplit(t *testing.T) {
	if _, _, err := SplitFee(types.MinFeeUMK - 1); err == nil {
		t.Error("低于最低手续费 0.01 MK 应报错")
	}
	val, burn, err := SplitFee(100_000) // 0.1 MK
	if err != nil {
		t.Fatal(err)
	}
	if val != 90_000 || burn != 10_000 {
		t.Errorf("分账错误: validator=%d burn=%d, want 90000/10000", val, burn)
	}
}
