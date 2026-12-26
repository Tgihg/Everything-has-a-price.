package node

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mapk/mapk-chain/x/mk/types"
)

func TestAPIEndpoints(t *testing.T) {
	g, valKeys, team := testGenesis(t, 4)
	alice, _ := GenerateKey("alice")
	n, err := NewNode(Config{
		Genesis: g, Key: valKeys[0], DataDir: t.TempDir(),
		Logger: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 手工塞一个已确认区块（高度 1，含一笔 team->alice 交易）
	tx, err := SignTx(team, alice.Address, 3_000_000, types.MinFeeUMK, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := &Block{
		Height: 1, Round: 0, PrevHash: "genesis", Timestamp: 1766793600,
		Proposer: valKeys[0].Address, RewardUMK: 5_000_000, Txs: []*Tx{tx},
	}
	b.Hash = b.ComputeHash()
	n.mu.Lock()
	n.blocks = append(n.blocks, &CommittedBlock{Block: b, Votes: []*Vote{{}, {}, {}}})
	n.state.Height = 1
	n.state.LastHash = b.Hash
	n.state.Balances[alice.Address] = 3_000_000
	n.state.TotalIssuedUMK += 5_000_000
	n.mu.Unlock()

	srv := httptest.NewServer(n.apiHandler())
	defer srv.Close()

	get := func(path string) (int, http.Header, map[string]any) {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, resp.Header, body
	}

	// /status + CORS
	code, hdr, status := get("/status")
	if code != 200 || hdr.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("/status code=%d cors=%q", code, hdr.Get("Access-Control-Allow-Origin"))
	}
	if status["height"].(float64) != 1 || status["validators"].(float64) != 4 ||
		status["total_issued_mk"] != "10000005" || status["last_hash"] != b.Hash {
		t.Errorf("bad /status: %v", status)
	}

	// CORS 预检
	req, _ := http.NewRequest(http.MethodOptions, srv.URL+"/tx", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent ||
		resp.Header.Get("Access-Control-Allow-Methods") == "" {
		t.Errorf("OPTIONS preflight code=%d", resp.StatusCode)
	}

	// /blocks 列表
	code, _, list := get("/blocks?limit=10")
	blocks, _ := list["blocks"].([]any)
	if code != 200 || len(blocks) != 1 {
		t.Fatalf("/blocks code=%d body=%v", code, list)
	}
	first := blocks[0].(map[string]any)
	if first["height"].(float64) != 1 || first["tx_count"].(float64) != 1 ||
		first["reward_mk"] != "5" || first["vote_count"].(float64) != 3 ||
		first["proposer_name"] != "val1" || first["hash"] != b.Hash {
		t.Errorf("bad block summary: %v", first)
	}

	// /block 详情含 tx_id
	code, _, detail := get("/block?height=1")
	blk := detail["block"].(map[string]any)
	txs := blk["txs"].([]any)
	if code != 200 || len(txs) != 1 || txs[0].(map[string]any)["tx_id"] != tx.ID() {
		t.Errorf("bad /block detail: %v", detail)
	}
	if code, _, _ := get("/block?height=99"); code != http.StatusNotFound {
		t.Errorf("/block?height=99 code=%d want 404", code)
	}

	// /validators
	code, _, vals := get("/validators")
	if code != 200 || vals["count"].(float64) != 4 || vals["quorum_needed"].(float64) != 3 {
		t.Errorf("bad /validators: %v", vals)
	}
	v0 := vals["validators"].([]any)[0].(map[string]any)
	if v0["stake_mk"] != "12000" || v0["address"] == "" {
		t.Errorf("bad validator view: %v", v0)
	}

	// /account
	code, _, acct := get("/account?address=" + alice.Address)
	if code != 200 || acct["balance_mk"] != "3" || acct["balance_umk"].(float64) != 3_000_000 {
		t.Errorf("bad /account: %v", acct)
	}

	// GET /tx?id= 已确认
	code, _, txResp := get("/tx?id=" + tx.ID())
	if code != 200 || txResp["status"] != "confirmed" || txResp["height"].(float64) != 1 {
		t.Errorf("bad GET /tx: %v", txResp)
	}

	// POST /tx 有效签名交易（team nonce 已用 0 在区块里，但状态 nonce 未推进，
	// 这里手工推进到 1 后用 nonce=1 再发一笔）
	n.mu.Lock()
	n.state.Nonces[team.Address] = 1
	n.mu.Unlock()
	tx2, err := SignTx(team, alice.Address, 1_500_000, types.MinFeeUMK, 1)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(tx2)
	resp2, err := http.Post(srv.URL+"/tx", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var postResp map[string]any
	json.NewDecoder(resp2.Body).Decode(&postResp)
	resp2.Body.Close()
	if resp2.StatusCode != 200 || postResp["tx_id"] != tx2.ID() {
		t.Fatalf("POST /tx code=%d body=%v", resp2.StatusCode, postResp)
	}
	// mempool 中可查
	code, _, txResp2 := get("/tx?id=" + tx2.ID())
	if code != 200 || txResp2["status"] != "in mempool" {
		t.Errorf("mempool tx lookup: %v", txResp2)
	}

	// POST /tx 篡改签名应被拒
	tx2.AmountUMK = 9_000_000
	body, _ = json.Marshal(tx2)
	resp3, err := http.Post(srv.URL+"/tx", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Errorf("tampered tx POST code=%d want 400", resp3.StatusCode)
	}
}

func TestFormatMK(t *testing.T) {
	cases := map[int64]string{
		0: "0", 10_000: "0.01", 1_500_000: "1.5", 5_000_000: "5",
		10_000_005_000_000: "10000005", 1: "0.000001", -2_500_000: "-2.5",
	}
	for umk, want := range cases {
		if got := formatMK(umk); got != want {
			t.Errorf("formatMK(%d)=%q want %q", umk, got, want)
		}
	}
}
