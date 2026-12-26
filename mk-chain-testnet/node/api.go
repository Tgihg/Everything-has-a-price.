package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mapk/mapk-chain/x/mk/types"
)

// HTTP API（无鉴权，仅供测试网钱包/区块浏览器使用，勿把 API 端口暴露到公网）：
//
//	GET  /status              链状态：高度/最新哈希/验证者数/累计发行/已销毁
//	GET  /blocks?limit=20     最新区块列表（新→旧，limit 上限 100）
//	GET  /block?height=N      按高度查区块详情（含交易与投票）
//	GET  /validators          验证者列表
//	GET  /account?address=    按地址查余额 + nonce
//	GET  /tx?id=              按交易 ID 查状态（mempool / 已确认及所在高度）
//	POST /tx                  提交已签名交易 JSON
//
// 全部端点带 CORS 头，方便钱包/浏览器网页跨域调用。

func (n *Node) apiHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", n.handleStatus)
	mux.HandleFunc("/blocks", n.handleBlocks)
	mux.HandleFunc("/block", n.handleBlock)
	mux.HandleFunc("/validators", n.handleValidators)
	mux.HandleFunc("/account", n.handleAccount)
	mux.HandleFunc("/tx", n.handleTx)
	return corsMiddleware(mux)
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// formatMK 把 umk 格式化成 MK 字符串（6 位小数，去尾零），避免前端浮点误差
func formatMK(umk int64) string {
	neg := umk < 0
	if neg {
		umk = -umk
	}
	whole := umk / 1_000_000
	frac := umk % 1_000_000
	s := fmt.Sprintf("%d", whole)
	if frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	if neg {
		s = "-" + s
	}
	return s
}

func (n *Node) proposerName(addr string) string {
	for _, v := range n.cfg.Genesis.Validators {
		if v.Address == addr {
			return v.Name
		}
	}
	return ""
}

type txView struct {
	TxID string `json:"tx_id"`
	*Tx
}

type blockSummary struct {
	Height       int64  `json:"height"`
	Round        int64  `json:"round"`
	PrevHash     string `json:"prev_hash"`
	Timestamp    int64  `json:"timestamp_unix"`
	Proposer     string `json:"proposer"`
	ProposerName string `json:"proposer_name"`
	RewardUMK    int64  `json:"reward_umk"`
	RewardMK     string `json:"reward_mk"`
	TxCount      int    `json:"tx_count"`
	Hash         string `json:"hash"`
	VoteCount    int    `json:"vote_count"`
}

func (n *Node) summarize(cb *CommittedBlock) blockSummary {
	b := cb.Block
	return blockSummary{
		Height: b.Height, Round: b.Round, PrevHash: b.PrevHash,
		Timestamp: b.Timestamp, Proposer: b.Proposer,
		ProposerName: n.proposerName(b.Proposer),
		RewardUMK:    b.RewardUMK, RewardMK: formatMK(b.RewardUMK),
		TxCount: len(b.Txs), Hash: b.Hash, VoteCount: len(cb.Votes),
	}
}

func (n *Node) handleStatus(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	writeJSON(w, map[string]any{
		"chain_id": n.cfg.Genesis.ChainID, "chain_name": n.cfg.Genesis.ChainName,
		"node": n.cfg.Key.Name, "address": n.ID(),
		"validator": n.IsValidator(), "height": n.state.Height, "last_hash": n.state.LastHash,
		"validators": len(n.cfg.Genesis.Validators), "peers": len(n.peers),
		"mempool":            len(n.mempool),
		"total_issued_umk":   n.state.TotalIssuedUMK,
		"total_issued_mk":    formatMK(n.state.TotalIssuedUMK),
		"total_burned_umk":   n.state.TotalBurnedUMK,
		"total_burned_mk":    formatMK(n.state.TotalBurnedUMK),
		"block_time_seconds": types.BlockTimeSeconds,
		"min_fee_umk":        types.MinFeeUMK,
	})
}

func (n *Node) handleBlocks(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if s := r.URL.Query().Get("limit"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 100 {
		limit = 100
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	blocks := make([]blockSummary, 0, limit)
	for i := len(n.blocks) - 1; i >= 0 && len(blocks) < limit; i-- {
		blocks = append(blocks, n.summarize(n.blocks[i]))
	}
	writeJSON(w, map[string]any{"height": n.state.Height, "blocks": blocks})
}

func (n *Node) handleBlock(w http.ResponseWriter, r *http.Request) {
	h, err := strconv.ParseInt(r.URL.Query().Get("height"), 10, 64)
	if err != nil || h <= 0 {
		http.Error(w, "bad height", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, cb := range n.blocks {
		if cb.Block.Height == h {
			txs := make([]txView, 0, len(cb.Block.Txs))
			for _, tx := range cb.Block.Txs {
				txs = append(txs, txView{TxID: tx.ID(), Tx: tx})
			}
			writeJSON(w, map[string]any{
				"block": map[string]any{
					"height": cb.Block.Height, "round": cb.Block.Round,
					"prev_hash": cb.Block.PrevHash, "timestamp_unix": cb.Block.Timestamp,
					"proposer": cb.Block.Proposer, "proposer_name": n.proposerName(cb.Block.Proposer),
					"reward_umk": cb.Block.RewardUMK, "reward_mk": formatMK(cb.Block.RewardUMK),
					"tx_count": len(txs), "txs": txs,
					"hash": cb.Block.Hash, "proposer_sig_hex": cb.Block.ProposerSig,
				},
				"votes": cb.Votes, "vote_count": len(cb.Votes),
			})
			return
		}
	}
	http.Error(w, "block not found", http.StatusNotFound)
}

func (n *Node) handleValidators(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	type valView struct {
		Name       string `json:"name"`
		Address    string `json:"address"`
		PubKeyHex  string `json:"pubkey_hex"`
		StakeUMK   int64  `json:"stake_umk"`
		StakeMK    string `json:"stake_mk"`
		BalanceUMK int64  `json:"balance_umk"`
		BalanceMK  string `json:"balance_mk"`
	}
	vals := make([]valView, 0, len(n.cfg.Genesis.Validators))
	for _, v := range n.cfg.Genesis.SortedValidators() {
		bal := n.state.Balances[v.Address]
		vals = append(vals, valView{
			Name: v.Name, Address: v.Address, PubKeyHex: v.PubKeyHex,
			StakeUMK: v.StakeUMK, StakeMK: formatMK(v.StakeUMK),
			BalanceUMK: bal, BalanceMK: formatMK(bal),
		})
	}
	total := len(vals)
	writeJSON(w, map[string]any{
		"validators": vals, "count": total,
		"quorum_needed": total*2/3 + 1, // votes*3 > total*2 的最小票数
	})
}

func (n *Node) handleAccount(w http.ResponseWriter, r *http.Request) {
	addr := r.URL.Query().Get("address")
	if addr == "" {
		http.Error(w, "address required", http.StatusBadRequest)
		return
	}
	bal, nonce := n.Balance(addr)
	writeJSON(w, map[string]any{
		"address": addr, "balance_umk": bal, "balance_mk": formatMK(bal), "nonce": nonce,
	})
}

func (n *Node) handleTx(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var tx Tx
		if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := n.SubmitTx(&tx); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"tx_id": tx.ID(), "status": "in mempool"})
	case http.MethodGet:
		id := r.URL.Query().Get("id")
		if id == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		if tx, ok := n.mempool[id]; ok {
			writeJSON(w, map[string]any{
				"tx_id": id, "status": "in mempool", "height": nil,
				"tx": txView{TxID: id, Tx: tx},
			})
			return
		}
		for _, cb := range n.blocks {
			for _, tx := range cb.Block.Txs {
				if tx.ID() == id {
					writeJSON(w, map[string]any{
						"tx_id": id, "status": "confirmed", "height": cb.Block.Height,
						"tx": txView{TxID: id, Tx: tx},
					})
					return
				}
			}
		}
		http.Error(w, "tx not found", http.StatusNotFound)
	default:
		http.Error(w, "GET or POST only", http.StatusMethodNotAllowed)
	}
}
