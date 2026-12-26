package node

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mapk/mapk-chain/x/mk/keeper"
	"github.com/mapk/mapk-chain/x/mk/types"
)

// State 链状态：余额、nonce、累计发行/销毁。由创世 + 已确认区块重放得出。
type State struct {
	Height         int64            `json:"height"`
	LastHash       string           `json:"last_hash"`
	Balances       map[string]int64 `json:"balances_umk"`
	Nonces         map[string]int64 `json:"nonces"`
	TotalIssuedUMK int64            `json:"total_issued_umk"`
	TotalBurnedUMK int64            `json:"total_burned_umk"`
}

func GenesisState(g *Genesis) *State {
	s := &State{Height: 0, LastHash: "genesis", Balances: map[string]int64{}, Nonces: map[string]int64{}}
	for addr, amt := range g.Allocations {
		s.Balances[addr] += amt
		s.TotalIssuedUMK += amt
	}
	return s
}

func (s *State) Clone() *State {
	c := *s
	c.Balances = make(map[string]int64, len(s.Balances))
	for k, v := range s.Balances {
		c.Balances[k] = v
	}
	c.Nonces = make(map[string]int64, len(s.Nonces))
	for k, v := range s.Nonces {
		c.Nonces[k] = v
	}
	return &c
}

// CheckTxAgainst 检查一笔交易对当前状态是否可执行（余额/nonce）
func (s *State) CheckTxAgainst(tx *Tx) error {
	if err := tx.VerifyBasic(); err != nil {
		return err
	}
	if tx.Nonce != s.Nonces[tx.From] {
		return fmt.Errorf("bad nonce: tx %d, account %d", tx.Nonce, s.Nonces[tx.From])
	}
	if s.Balances[tx.From] < tx.AmountUMK+tx.FeeUMK {
		return errors.New("insufficient balance")
	}
	return nil
}

// applyTx 在状态上执行一笔已校验的交易，手续费 90% 给提议者、10% 销毁
func (s *State) applyTx(tx *Tx, proposer string) error {
	if err := s.CheckTxAgainst(tx); err != nil {
		return err
	}
	valFee, burn, err := keeper.SplitFee(tx.FeeUMK)
	if err != nil {
		return err
	}
	s.Balances[tx.From] -= tx.AmountUMK + tx.FeeUMK
	s.Balances[tx.To] += tx.AmountUMK
	s.Balances[proposer] += valFee
	s.TotalBurnedUMK += burn
	s.Nonces[tx.From]++
	return nil
}

// ValidateAndApplyBlock 校验并应用一个已确认区块到状态（调用方先 Clone 做试算时用副本）
func (s *State) ValidateAndApplyBlock(g *Genesis, b *Block) error {
	if b.Height != s.Height+1 {
		return fmt.Errorf("height gap: block %d, tip %d", b.Height, s.Height)
	}
	if b.PrevHash != s.LastHash {
		return errors.New("prev hash mismatch")
	}
	if err := ValidateBlockStructure(g, b); err != nil {
		return err
	}
	// 先在副本上试算全部交易，全部成功才落到真状态
	trial := s.Clone()
	for _, tx := range b.Txs {
		if err := trial.applyTx(tx, b.Proposer); err != nil {
			return fmt.Errorf("tx %s: %w", tx.ID()[:8], err)
		}
	}
	trial.Balances[b.Proposer] += b.RewardUMK
	trial.TotalIssuedUMK += b.RewardUMK
	trial.Height = b.Height
	trial.LastHash = b.Hash
	*s = *trial
	return nil
}

// ---------- 持久化：blocks.jsonl（已确认区块+投票）+ state.json 快照 ----------

func blocksPath(dataDir string) string { return filepath.Join(dataDir, "blocks.jsonl") }
func statePath(dataDir string) string  { return filepath.Join(dataDir, "state.json") }

// LoadChain 从数据目录重放已确认区块恢复状态。无数据则返回创世状态。
func LoadChain(g *Genesis, dataDir string) (*State, []*CommittedBlock, error) {
	state := GenesisState(g)
	var blocks []*CommittedBlock
	f, err := os.Open(blocksPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return state, blocks, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var cb CommittedBlock
		if err := json.Unmarshal(line, &cb); err != nil {
			return nil, nil, fmt.Errorf("corrupt blocks.jsonl: %w", err)
		}
		if err := ValidateVotes(g, cb.Block, cb.Votes); err != nil {
			return nil, nil, fmt.Errorf("stored block %d votes invalid: %w", cb.Block.Height, err)
		}
		if err := state.ValidateAndApplyBlock(g, cb.Block); err != nil {
			return nil, nil, fmt.Errorf("stored block %d invalid: %w", cb.Block.Height, err)
		}
		blocks = append(blocks, &cb)
	}
	return state, blocks, sc.Err()
}

// AppendBlock 追加已确认区块到 blocks.jsonl 并刷新 state.json 快照
func AppendBlock(dataDir string, cb *CommittedBlock, state *State) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(blocksPath(dataDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	b, err := json.Marshal(cb)
	if err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()
	sb, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(dataDir), append(sb, '\n'), 0o644)
}

var _ = types.MinFeeUMK
