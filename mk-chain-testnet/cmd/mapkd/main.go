// mapkd — MAPK Mainnet Public Chain 节点入口（多节点测试网版）
//
// 用法:
//
//	mapkd init-testnet --out testnet-data --validators 4   生成创世+验证者/预挖密钥
//	mapkd keygen --name alice --out alice.json              生成账户密钥
//	mapkd node --genesis genesis.json --key val1.json --listen 0.0.0.0:26656 \
//	           --peers 127.0.0.1:26657,127.0.0.1:26658 --data data/val1 --api 127.0.0.1:27656
//	mapkd send --key team.json --to mapk1... --amount-mk 1.5 --node http://127.0.0.1:27656
//	mapkd stake --key val5.json --amount-mk 12000 --name val5 --node http://127.0.0.1:27656
//	mapkd unstake --key val5.json --node http://127.0.0.1:27656
//	mapkd status --node http://127.0.0.1:27656
//	mapkd balance --address mapk1... --node http://127.0.0.1:27656
//	mapkd run [blocks] [fast]                               旧单机模拟演示
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mapk/mapk-chain/chain"
	"github.com/mapk/mapk-chain/node"
	"github.com/mapk/mapk-chain/x/mk/types"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	var err error
	switch os.Args[1] {
	case "init-testnet":
		err = cmdInitTestnet(os.Args[2:])
	case "keygen":
		err = cmdKeygen(os.Args[2:])
	case "node":
		err = cmdNode(os.Args[2:])
	case "send":
		err = cmdSend(os.Args[2:])
	case "stake":
		err = cmdStake(os.Args[2:])
	case "unstake":
		err = cmdUnstake(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "balance":
		err = cmdBalance(os.Args[2:])
	case "run":
		cmdRunSim(os.Args[2:])
	case "init":
		cmdInitParams()
	default:
		usage()
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println("用法: mapkd <init-testnet|keygen|node|send|stake|unstake|status|balance|run|init> [参数]")
	fmt.Println("详见 README.md")
}

func cmdInitTestnet(args []string) error {
	fs := flag.NewFlagSet("init-testnet", flag.ExitOnError)
	out := fs.String("out", "testnet-data", "输出目录")
	nVal := fs.Int("validators", 4, "验证者数量（1..105）")
	unbonding := fs.Int64("unbonding-blocks", 0, "退出解绑期块数（0=默认7天=302400块；测试可用小值）")
	valsetDelay := fs.Int64("valset-delay-blocks", 0, "验证者集变更延迟生效块数（0=默认10块）")
	fs.Parse(args)
	if *nVal < 1 || *nVal > types.MaxValidators {
		return fmt.Errorf("validators must be 1..%d", types.MaxValidators)
	}
	keysDir := filepath.Join(*out, "keys")
	if err := os.MkdirAll(keysDir, 0o755); err != nil {
		return err
	}
	genesis := &node.Genesis{
		ChainID: types.ChainID, ChainName: types.ChainName,
		Allocations:       map[string]int64{},
		UnbondingBlocks:   *unbonding,
		ValSetDelayBlocks: *valsetDelay,
	}
	for i := 1; i <= *nVal; i++ {
		name := fmt.Sprintf("val%d", i)
		key, err := node.GenerateKey(name)
		if err != nil {
			return err
		}
		if err := key.Save(filepath.Join(keysDir, name+".json")); err != nil {
			return err
		}
		genesis.Validators = append(genesis.Validators, node.GenesisValidator{
			Name: name, Address: key.Address, PubKeyHex: key.PubKeyHex, MLDSAPubHex: key.MLDSAPubHex,
			StakeUMK: types.ValidatorMinStakeUMK,
		})
		fmt.Printf("验证者 %s 地址 %s 质押 12000 MK\n", name, key.Address)
	}
	premine := []struct {
		name string
		amt  int64
	}{
		{"team", types.PremineTeamUMK},
		{"airdrop", types.PremineAirdropUMK},
		{"liquidity", types.PremineLiquidityUMK},
	}
	for _, p := range premine {
		key, err := node.GenerateKey(p.name)
		if err != nil {
			return err
		}
		if err := key.Save(filepath.Join(keysDir, p.name+".json")); err != nil {
			return err
		}
		genesis.Allocations[key.Address] = p.amt
		fmt.Printf("预挖 %s 地址 %s 金额 %d MK\n", p.name, key.Address, p.amt/1_000_000)
	}
	if err := genesis.Validate(); err != nil {
		return err
	}
	genesisPath := filepath.Join(*out, "genesis.json")
	if err := genesis.Save(genesisPath); err != nil {
		return err
	}
	fmt.Println("创世文件:", genesisPath)
	fmt.Println("密钥目录:", keysDir, "（测试网密钥，勿用于主网资产）")
	return nil
}

func cmdKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	name := fs.String("name", "account", "账户名")
	out := fs.String("out", "", "密钥文件路径")
	fs.Parse(args)
	if *out == "" {
		return fmt.Errorf("--out required")
	}
	key, err := node.GenerateKey(*name)
	if err != nil {
		return err
	}
	if err := key.Save(*out); err != nil {
		return err
	}
	fmt.Printf("账户 %s 地址 %s 密钥已保存 %s\n", key.Name, key.Address, *out)
	return nil
}

func cmdNode(args []string) error {
	fs := flag.NewFlagSet("node", flag.ExitOnError)
	genesisPath := fs.String("genesis", "testnet-data/genesis.json", "创世文件")
	keyPath := fs.String("key", "", "节点密钥文件")
	listen := fs.String("listen", "0.0.0.0:26656", "P2P 监听地址")
	peersFlag := fs.String("peers", "", "对端 P2P 地址，逗号分隔")
	dataDir := fs.String("data", "", "数据目录")
	apiAddr := fs.String("api", "", "HTTP API 监听地址，可空")
	blockTimeMs := fs.Int("block-time-ms", types.BlockTimeSeconds*1000, "出块间隔毫秒（定版 2000）")
	fs.Parse(args)
	if *keyPath == "" || *dataDir == "" {
		return fmt.Errorf("--key and --data required")
	}
	genesis, err := node.LoadGenesis(*genesisPath)
	if err != nil {
		return err
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	var peers []string
	if *peersFlag != "" {
		peers = strings.Split(*peersFlag, ",")
	}
	n, err := node.NewNode(node.Config{
		Genesis: genesis, Key: key, Listen: *listen, Peers: peers,
		DataDir: *dataDir, APIAddr: *apiAddr,
		BlockTime: time.Duration(*blockTimeMs) * time.Millisecond,
		Logger:    log.New(os.Stdout, "["+key.Name+"] ", log.LstdFlags|log.Lmicroseconds),
	})
	if err != nil {
		return err
	}
	if err := n.Start(); err != nil {
		return err
	}
	select {}
}

func parseMK(s string) (int64, error) {
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("bad amount %q", s)
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 {
		return 0, fmt.Errorf("bad amount %q", s)
	}
	frac := int64(0)
	if len(parts) == 2 {
		f := parts[1]
		if len(f) > 6 {
			return 0, fmt.Errorf("amount %q exceeds 6 decimals", s)
		}
		for len(f) < 6 {
			f += "0"
		}
		frac, err = strconv.ParseInt(f, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("bad amount %q", s)
		}
	}
	return whole*1_000_000 + frac, nil
}

func getJSON(url string, out any) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

func cmdSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	keyPath := fs.String("key", "", "发送方密钥文件")
	to := fs.String("to", "", "收款地址")
	amountMK := fs.String("amount-mk", "", "转账金额（MK）")
	feeMK := fs.String("fee-mk", "0.01", "手续费（MK，最低 0.01）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *to == "" || *amountMK == "" {
		return fmt.Errorf("--key, --to, --amount-mk required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	amount, err := parseMK(*amountMK)
	if err != nil {
		return err
	}
	fee, err := parseMK(*feeMK)
	if err != nil {
		return err
	}
	var acct struct {
		BalanceUMK int64 `json:"balance_umk"`
		Nonce      int64 `json:"nonce"`
	}
	if err := getJSON(*nodeURL+"/account?address="+key.Address, &acct); err != nil {
		return err
	}
	tx, err := node.SignTx(key, *to, amount, fee, acct.Nonce)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(tx)
	resp, err := http.Post(*nodeURL+"/tx", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("submit tx: %s: %s", resp.Status, strings.TrimSpace(string(respBody)))
	}
	fmt.Printf("交易已提交 tx_id=%s from=%s to=%s amount=%s MK fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, tx.To, *amountMK, *feeMK, tx.Nonce)
	fmt.Println("节点响应:", strings.TrimSpace(string(respBody)))
	return nil
}

func submitTx(nodeURL string, tx *node.Tx) error {
	body, _ := json.Marshal(tx)
	resp, err := http.Post(nodeURL+"/tx", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("submit tx: %s: %s", resp.Status, strings.TrimSpace(string(respBody)))
	}
	fmt.Println("节点响应:", strings.TrimSpace(string(respBody)))
	return nil
}

func fetchNonce(nodeURL, address string) (int64, error) {
	var acct struct {
		Nonce int64 `json:"nonce"`
	}
	if err := getJSON(nodeURL+"/account?address="+address, &acct); err != nil {
		return 0, err
	}
	return acct.Nonce, nil
}

func cmdStake(args []string) error {
	fs := flag.NewFlagSet("stake", flag.ExitOnError)
	keyPath := fs.String("key", "", "质押账户密钥文件")
	amountMK := fs.String("amount-mk", "", "质押金额（MK，成为验证者需累计 >= 12000）")
	name := fs.String("name", "", "验证者名字（可选）")
	feeMK := fs.String("fee-mk", "0.01", "手续费（MK，最低 0.01）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *amountMK == "" {
		return fmt.Errorf("--key, --amount-mk required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	amount, err := parseMK(*amountMK)
	if err != nil {
		return err
	}
	fee, err := parseMK(*feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	valName := *name
	if valName == "" {
		valName = key.Name
	}
	tx, err := node.SignStakeTx(key, valName, amount, fee, nonce)
	if err != nil {
		return err
	}
	fmt.Printf("质押交易已提交 tx_id=%s from=%s amount=%s MK fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, *amountMK, *feeMK, tx.Nonce)
	fmt.Println("提示: 质押累计 >= 12000 MK 后进入候选集，验证者集变更延迟若干块生效（见 /validators）")
	return submitTx(*nodeURL, tx)
}

func cmdUnstake(args []string) error {
	fs := flag.NewFlagSet("unstake", flag.ExitOnError)
	keyPath := fs.String("key", "", "验证者密钥文件")
	feeMK := fs.String("fee-mk", "0.01", "手续费（MK，最低 0.01）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" {
		return fmt.Errorf("--key required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	fee, err := parseMK(*feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := node.SignUnstakeTx(key, fee, nonce)
	if err != nil {
		return err
	}
	fmt.Printf("退出交易已提交 tx_id=%s from=%s fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, *feeMK, tx.Nonce)
	fmt.Println("提示: 进入解绑期后不再出块/投票，期满质押币回到可用余额（解绑期见 /validators）")
	return submitTx(*nodeURL, tx)
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	var status map[string]any
	if err := getJSON(*nodeURL+"/status", &status); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(status, "", "  ")
	fmt.Println(string(b))
	return nil
}

func cmdBalance(args []string) error {
	fs := flag.NewFlagSet("balance", flag.ExitOnError)
	address := fs.String("address", "", "查询地址")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *address == "" {
		return fmt.Errorf("--address required")
	}
	var acct struct {
		BalanceUMK int64 `json:"balance_umk"`
		Nonce      int64 `json:"nonce"`
	}
	if err := getJSON(*nodeURL+"/account?address="+*address, &acct); err != nil {
		return err
	}
	fmt.Printf("地址 %s 余额 %.6f MK (%d umk) nonce=%d\n",
		*address, float64(acct.BalanceUMK)/1e6, acct.BalanceUMK, acct.Nonce)
	return nil
}

func cmdRunSim(args []string) {
	blocks := 5
	if len(args) > 0 {
		blocks, _ = strconv.Atoi(args[0])
	}
	interval := time.Duration(types.BlockTimeSeconds) * time.Second
	if len(args) > 1 && args[1] == "fast" {
		interval = 0
	}
	c := chain.NewChain()
	c.InitGenesis("mapk1team", "mapk1airdrop", "mapk1liquidity")
	for _, v := range []string{"mapk1val1", "mapk1val2", "mapk1val3"} {
		if err := c.Validators.Register(v, types.ValidatorMinStakeUMK); err != nil {
			fmt.Println("验证者注册失败:", err)
			os.Exit(1)
		}
	}
	fmt.Printf("%s 测试网模拟启动：2 秒/块，验证者 %d 个\n", types.ChainName, c.Validators.Count())
	c.Run(blocks, interval)
}

func cmdInitParams() {
	genesis := map[string]any{
		"chain_name": types.ChainName, "chain_id": types.ChainID,
		"block_time_seconds": types.BlockTimeSeconds,
		"initial_reward_mk":  5, "reduction_interval_blocks": types.ReductionInterval,
		"reduction_factor": 0.98, "max_supply": "none",
		"validator_min_stake_mk": 12000, "max_validators": types.MaxValidators,
		"premine_mk": map[string]int{"team": 5000000, "airdrop": 2500000, "liquidity": 2500000},
		"fee":        map[string]any{"min_mk": 0.01, "validator_pct": 90, "burn_pct": 10},
		"signature":  "Ed25519 + ML-DSA-44 hybrid dual-sign (FIPS 204)",
	}
	b, _ := json.MarshalIndent(genesis, "", "  ")
	os.MkdirAll("config", 0o755)
	os.WriteFile("config/genesis.json", b, 0o644)
	fmt.Println(string(b))
	fmt.Println("创世配置已写入 config/genesis.json")
}
