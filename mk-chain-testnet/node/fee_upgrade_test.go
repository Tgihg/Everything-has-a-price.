package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

// 浮动基础费纯函数：涨跌幅度、下限、旧状态（0）兼容
func TestNextBaseFee(t *testing.T) {
	floor := int64(types.BaseFeeFloorUMK) // 100000
	cases := []struct {
		prev  int64
		count int
		want  int64
	}{
		{0, 0, floor},          // 旧状态无字段 + 空块 -> 下限
		{0, 50, floor},         // 目标交易数 -> 不变
		{floor, 50, floor},     // 目标 -> 不变
		{floor, 100, 112_500},  // 2 倍目标 -> +12.5%
		{floor, 150, 125_000},  // 3 倍目标 -> +25%（偏离 200% 线性缩放）
		{floor, 75, 106_250},   // 偏离 +50% -> +6.25%
		{200_000, 25, 187_500}, // 偏离 -50% -> -6.25%
		{200_000, 0, 175_000},  // 空块 -> -12.5%
		{floor, 0, floor},      // 已在下限，空块不跌破
		{101_000, 0, floor},    // 下调越过下限时钳制
		{floor, 51, 100_250},   // 偏离 +2% -> +0.25%
	}
	for _, c := range cases {
		if got := keeper.NextBaseFee(c.prev, c.count); got != c.want {
			t.Errorf("NextBaseFee(%d,%d)=%d want %d", c.prev, c.count, got, c.want)
		}
	}
	// 连续满块单调上涨、连续空块单调回落到下限
	b := floor
	for i := 0; i < 20; i++ {
		nb := keeper.NextBaseFee(b, 100)
		if nb <= b {
			t.Fatalf("full block should raise base fee: %d -> %d", b, nb)
		}
		b = nb
	}
	for i := 0; i < 100 && b > floor; i++ {
		b = keeper.NextBaseFee(b, 0)
	}
	if b != floor {
		t.Errorf("empty blocks should decay base fee to floor, got %d", b)
	}
}

func TestSplitFeeDynamic(t *testing.T) {
	tip, burn, err := keeper.SplitFeeDynamic(150_000, 100_000)
	if err != nil || tip != 50_000 || burn != 100_000 {
		t.Errorf("SplitFeeDynamic(150000,100000)=%d/%d err=%v want 50000/100000", tip, burn, err)
	}
	if _, _, err := keeper.SplitFeeDynamic(99_999, 100_000); err == nil {
		t.Error("fee below base fee should be rejected")
	}
	tip, burn, err = keeper.SplitFeeDynamic(100_000, 100_000)
	if err != nil || tip != 0 || burn != 100_000 {
		t.Errorf("exact base fee: tip=%d burn=%d err=%v want 0/100000", tip, burn, err)
	}
}

// 激活前后规则 + 分账 + 基础费随区块演化
func TestFeeUpgradeActivation(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	alice, _ := GenerateKey("alice")
	keys := map[string]*KeyFile{}
	for _, k := range valKeys {
		keys[k.Address] = k
	}
	s := GenesisState(g)
	// 跳到激活前两块（状态其余部分与创世一致，模拟长跑主网）
	s.Height = types.FeeUpgradeHeight - 2
	s.LastHash = "pre-upgrade-tip"

	// 激活前一块（39999）：旧规则，0.01 MK 手续费合法，90/10 分账
	if got := s.RequiredMinFee(types.FeeUpgradeHeight - 1); got != types.MinFeeUMK {
		t.Fatalf("pre-upgrade min fee=%d want %d", got, types.MinFeeUMK)
	}
	tx1, _ := SignTx(team, alice.Address, 1_000_000, types.MinFeeUMK, 0)
	burnBefore := s.TotalBurnedUMK
	applyTestBlock(t, s, keys, tx1) // height 39999
	if s.TotalBurnedUMK-burnBefore != 1_000 {
		t.Errorf("pre-upgrade burn=%d want 1000 (10%% of 0.01 MK)", s.TotalBurnedUMK-burnBefore)
	}
	if s.BaseFeeUMK != 0 {
		t.Errorf("base fee should stay unset pre-upgrade, got %d", s.BaseFeeUMK)
	}

	// 激活块（40000）：最低费变为基础费 0.1 MK，旧费率交易被拒
	if got := s.RequiredMinFee(types.FeeUpgradeHeight); got != types.BaseFeeFloorUMK {
		t.Fatalf("activation min fee=%d want %d", got, types.BaseFeeFloorUMK)
	}
	cheap, _ := SignTx(team, alice.Address, 1_000_000, types.MinFeeUMK, 1)
	if err := s.CheckTxAgainst(cheap); err == nil {
		t.Error("0.01 MK fee should be rejected at activation height")
	}
	// fee = 基础费 + 0.05 MK 小费：基础费全销毁，小费归提块者（块收入）
	tx2, _ := SignTx(team, alice.Address, 1_000_000, 150_000, 1)
	burnBefore = s.TotalBurnedUMK
	applyTestBlock(t, s, keys, tx2) // height 40000, 1 笔交易 < 目标 50
	if s.TotalBurnedUMK-burnBefore != 100_000 {
		t.Errorf("post-upgrade burn=%d want 100000 (full base fee)", s.TotalBurnedUMK-burnBefore)
	}
	// 1 笔交易：基础费下调但钳制在下限
	if s.BaseFeeUMK != types.BaseFeeFloorUMK {
		t.Errorf("base fee after near-empty block=%d want floor %d", s.BaseFeeUMK, types.BaseFeeFloorUMK)
	}

	// 拥堵块：100 笔交易（2 倍目标）-> 下一块基础费 +12.5%
	var txs []*Tx
	for i := int64(0); i < 100; i++ {
		tx, _ := SignTx(team, alice.Address, 1, types.BaseFeeFloorUMK, 2+i)
		txs = append(txs, tx)
	}
	applyTestBlock(t, s, keys, txs...) // height 40001
	if s.BaseFeeUMK != 112_500 {
		t.Fatalf("base fee after 100-tx block=%d want 112500", s.BaseFeeUMK)
	}
	// 此时按旧基础费出价应被拒，按新基础费合法
	stale, _ := SignTx(team, alice.Address, 1_000_000, types.BaseFeeFloorUMK, 102)
	if err := s.CheckTxAgainst(stale); err == nil {
		t.Error("fee at old base fee should be rejected after congestion rise")
	}
	okTx, _ := SignTx(team, alice.Address, 1_000_000, 112_500, 102)
	if err := s.CheckTxAgainst(okTx); err != nil {
		t.Errorf("fee at new base fee should pass: %v", err)
	}
	// 空块 -> 基础费 -12.5% 但不低于下限（112500*0.875=98437 -> 100000）
	applyTestBlock(t, s, keys) // height 40002 空块
	if s.BaseFeeUMK != types.BaseFeeFloorUMK {
		t.Errorf("base fee after empty block=%d want floor %d", s.BaseFeeUMK, types.BaseFeeFloorUMK)
	}
}

// 状态持久化：base_fee 落盘/恢复一致；旧状态 JSON 无字段时默认初始值
func TestBaseFeePersistence(t *testing.T) {
	g, _, _ := testGenesis(t, 4)
	s := GenesisState(g)
	s.Height = types.FeeUpgradeHeight + 10
	s.BaseFeeUMK = 123_456

	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.CurrentBaseFee() != 123_456 {
		t.Errorf("restored base fee=%d want 123456", restored.CurrentBaseFee())
	}

	// AppendBlock 写的 state.json 快照含 base_fee_umk
	dir := t.TempDir()
	cb := &CommittedBlock{Block: &Block{Height: s.Height, Hash: "x"}}
	if err := AppendBlock(dir, cb, s); err != nil {
		t.Fatal(err)
	}
	snap, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var snapState State
	if err := json.Unmarshal(snap, &snapState); err != nil {
		t.Fatal(err)
	}
	if snapState.BaseFeeUMK != 123_456 {
		t.Errorf("state.json base_fee_umk=%d want 123456", snapState.BaseFeeUMK)
	}

	// 旧状态文件（无 base_fee_umk 字段）-> 初始值
	var old State
	if err := json.Unmarshal([]byte(`{"height":31000,"balances_umk":{},"nonces":{},"stakes":{}}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.CurrentBaseFee() != types.BaseFeeInitialUMK {
		t.Errorf("legacy state base fee=%d want initial %d", old.CurrentBaseFee(), types.BaseFeeInitialUMK)
	}
	if old.RequiredMinFee(types.FeeUpgradeHeight) != types.BaseFeeInitialUMK {
		t.Error("legacy state at activation height should require initial base fee")
	}
	if old.RequiredMinFee(types.FeeUpgradeHeight-1) != types.MinFeeUMK {
		t.Error("legacy state pre-activation should require old min fee")
	}
}
