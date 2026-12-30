// mapkd — MAPK Mainnet Public Chain 节点入口（多节点测试网版）
//
// 用法:
//
//	mapkd init-testnet --out testnet-data --validators 4 [--chain-id mapk-mainnet-1] 生成创世+验证者/预挖密钥
//	mapkd keygen --name alice --out alice.json              生成账户密钥
//	mapkd node --genesis genesis.json --key val1.json --listen 0.0.0.0:26656 \
//	           --peers 127.0.0.1:26657,127.0.0.1:26658 --data data/val1 --api 127.0.0.1:27656
//	mapkd send --key team.json --to mapk1... --amount-mk 1.5 --node http://127.0.0.1:27656
//	mapkd stake --key val5.json --amount-mk 12000 --name val5 --node http://127.0.0.1:27656
//	mapkd unstake --key val5.json --node http://127.0.0.1:27656
//	mapkd delegate --key alice.json --validator mapk1... --amount-mk 1000 --node ...  委托（最低1 MK）
//	mapkd undelegate --key alice.json --validator mapk1... --amount-mk 1000 --node ... 取消委托（解绑期）
//	mapkd redelegate --key alice.json --from-validator mapk1... --to-validator mapk1... --amount-mk 1000 --node ... 转委托（不经解绑，冷却7天）
//	mapkd claim --key alice.json [--validator mapk1...] --node ...   领取收益（不填验证者=全部）
//	mapkd set-commission --key val1.json --commission-pct 10 --node ...  调整佣金（0-50%，延迟生效）
//	mapkd unjail --key val5.json --node http://127.0.0.1:27656        监禁期满申请回归
//	mapkd evidence --key reporter.json --evidence ev.json --node ...  提交双签证据（免手续费）
//	mapkd send-vote --key val.json --peer 127.0.0.1:26656 --height N --round R --hash HEX
//	                                                                  测试工具：向节点发送一笔签名投票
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
	case "delegate":
		err = cmdDelegate(os.Args[2:])
	case "undelegate":
		err = cmdUndelegate(os.Args[2:])
	case "auto-compound":
		err = cmdAutoCompound(os.Args[2:])
	case "redelegate":
		err = cmdRedelegate(os.Args[2:])
	case "claim":
		err = cmdClaim(os.Args[2:])
	case "set-commission":
		err = cmdSetCommission(os.Args[2:])
	case "unjail":
		err = cmdUnjail(os.Args[2:])
	case "evidence":
		err = cmdEvidence(os.Args[2:])
	case "send-vote":
		err = cmdSendVote(os.Args[2:])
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
	fmt.Println("用法: mapkd <init-testnet|keygen|node|send|stake|unstake|delegate|undelegate|redelegate|auto-compound|claim|set-commission|unjail|evidence|send-vote|status|balance|run|init> [参数]")
	fmt.Println("详见 README.md")
}

func cmdInitTestnet(args []string) error {
	fs := flag.NewFlagSet("init-testnet", flag.ExitOnError)
	out := fs.String("out", "testnet-data", "输出目录")
	chainID := fs.String("chain-id", types.ChainID, "链ID（测试网 mapk-testnet-1 / 主网 mapk-mainnet-1）")
	nVal := fs.Int("validators", 4, "验证者数量（1..14）")
	unbonding := fs.Int64("unbonding-blocks", 0, "退出解绑期块数（0=默认7天=302400块；测试可用小值）")
	valsetDelay := fs.Int64("valset-delay-blocks", 0, "验证者集变更延迟生效块数（0=默认10块）")
	slashBps := fs.Int64("slash-double-sign-bps", 0, "双签罚没比例基点（0=默认500=5%）")
	reporterBps := fs.Int64("slash-reporter-reward-bps", 0, "举报奖励占罚没额基点（0=默认1000=10%）")
	downtimeWindow := fs.Int64("downtime-window-blocks", 0, "离线统计窗口块数（0=默认1000；测试可用小值）")
	downtimeThreshold := fs.Int64("downtime-miss-threshold-bps", 0, "离线错过比例阈值基点（0=默认5000=>50%）")
	jailBlocks := fs.Int64("jail-blocks", 0, "离线监禁块数（0=默认43200=1天；测试可用小值）")
	minDelegationMK := fs.String("min-delegation-mk", "", "最低委托额 MK（空=默认1）")
	defaultCommissionBps := fs.Int64("default-commission-bps", 0, "验证者默认佣金基点（0=默认1000=10%）")
	maxCommissionBps := fs.Int64("max-commission-bps", 0, "佣金上限基点（0=默认5000=50%）")
	commissionDelay := fs.Int64("commission-delay-blocks", 0, "佣金变更延迟生效块数（0=默认100；测试可用小值）")
	redelegateCooldown := fs.Int64("redelegate-cooldown-blocks", 0, "转委托冷却期块数（0=默认302400=7天；测试可用小值）")
	autoCompoundMinMK := fs.String("auto-compound-min-mk", "", "自动复投阈值 MK（空=默认1）")
	autoCompoundInterval := fs.Int64("auto-compound-interval-blocks", 0, "自动复投结算间隔块数（0=默认10；测试可用1）")
	autoCompoundMax := fs.Int64("auto-compound-max-per-block", 0, "每块最多结算复投笔数（0=默认1000）")
	fs.Parse(args)
	var minDelegationUMK, autoCompoundMinUMK int64
	if *autoCompoundMinMK != "" {
		v, err := parseMK(*autoCompoundMinMK)
		if err != nil {
			return err
		}
		autoCompoundMinUMK = v
	}
	if *minDelegationMK != "" {
		v, err := parseMK(*minDelegationMK)
		if err != nil {
			return err
		}
		minDelegationUMK = v
	}
	if *nVal < 1 || *nVal > types.MaxValidators {
		return fmt.Errorf("validators must be 1..%d", types.MaxValidators)
	}
	keysDir := filepath.Join(*out, "keys")
	if err := os.MkdirAll(keysDir, 0o755); err != nil {
		return err
	}
	genesis := &node.Genesis{
		ChainID: *chainID, ChainName: types.ChainName,
		Allocations:                map[string]int64{},
		UnbondingBlocks:            *unbonding,
		ValSetDelayBlocks:          *valsetDelay,
		SlashDoubleSignBps:         *slashBps,
		SlashReporterRewardBps:     *reporterBps,
		DowntimeWindowBlocks:       *downtimeWindow,
		DowntimeMissThresholdBps:   *downtimeThreshold,
		JailBlocks:                 *jailBlocks,
		MinDelegationUMK:           minDelegationUMK,
		DefaultCommissionBps:       *defaultCommissionBps,
		MaxCommissionBps:           *maxCommissionBps,
		CommissionDelayBlocks:      *commissionDelay,
		RedelegateCooldownBlocks:   *redelegateCooldown,
		AutoCompoundMinUMK:         autoCompoundMinUMK,
		AutoCompoundIntervalBlocks: *autoCompoundInterval,
		AutoCompoundMaxPerBlock:    *autoCompoundMax,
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
		{"team", types.PremineTeamUMK - int64(*nVal)*types.ValidatorMinStakeUMK},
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
	if *chainID == types.MainnetChainID {
		fmt.Println("⚠️ 主网创世：全部密钥刚在本机生成，正式启动前应由各验证者/预挖持有方各自生成密钥、只汇总公钥地址重做创世；切勿把本目录密钥当正式主网密钥分发")
	} else {
		fmt.Println("密钥目录:", keysDir, "（测试网密钥，勿用于主网资产）")
	}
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
	pruneKeep := fs.Int64("prune-keep-blocks", node.DefaultPruneKeepBlocks, "保留完整投票/签名的最近区块数，窗口外剥离瘦身；0=归档模式永不修剪（可供新节点完整同步）")
	fs.Parse(args)
	if *keyPath == "" || *dataDir == "" {
		return fmt.Errorf("--key and --data required")
	}
	if *pruneKeep < 0 {
		return fmt.Errorf("--prune-keep-blocks must be >= 0 (0 = archive)")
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
		BlockTime:       time.Duration(*blockTimeMs) * time.Millisecond,
		PruneKeepBlocks: *pruneKeep,
		Logger:          log.New(os.Stdout, "["+key.Name+"] ", log.LstdFlags|log.Lmicroseconds),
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
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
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
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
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
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxTransfer, *to, "", amount, fee, acct.Nonce, 0, nil))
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

// fetchChainID 从节点 /status 读链ID，签名域分隔用（防测试网/主网重放）
func fetchChainID(nodeURL string) (string, error) {
	var st struct {
		ChainID string `json:"chain_id"`
	}
	if err := getJSON(nodeURL+"/status", &st); err != nil {
		return "", err
	}
	if st.ChainID == "" {
		return types.ChainID, nil
	}
	return st.ChainID, nil
}

// resolveFeeUMK 解析手续费：显式 --fee-mk 优先；为空时查节点 /status 的
// required_min_fee_umk（激活前 0.01 MK、激活后浮动基础费），并加 12.5%
// 缓冲（基础费每块最多涨 12.5%，缓冲部分激活后为小费归提块者），
// 避免交易因下一块基础费上涨而失效卡住 nonce。旧节点无此字段时
// 回退 min_fee_umk，再无则 0.1 MK。
func resolveFeeUMK(nodeURL, feeMK string) (int64, error) {
	if feeMK != "" {
		return parseMK(feeMK)
	}
	var st struct {
		RequiredMinFeeUMK int64 `json:"required_min_fee_umk"`
		MinFeeUMK         int64 `json:"min_fee_umk"`
	}
	if err := getJSON(nodeURL+"/status", &st); err != nil {
		return 0, fmt.Errorf("query node fee: %w", err)
	}
	required := st.RequiredMinFeeUMK
	if required <= 0 {
		required = st.MinFeeUMK
	}
	if required <= 0 {
		required = types.BaseFeeFloorUMK
	}
	return required + required/types.BaseFeeChangeDenom + 1, nil
}

func signForNode(nodeURL string, key *node.KeyFile, tx *node.Tx) (*node.Tx, error) {
	chainID, err := fetchChainID(nodeURL)
	if err != nil {
		return nil, err
	}
	return node.SignTxForChain(chainID, key, tx)
}

func cmdStake(args []string) error {
	fs := flag.NewFlagSet("stake", flag.ExitOnError)
	keyPath := fs.String("key", "", "质押账户密钥文件")
	amountMK := fs.String("amount-mk", "", "质押金额（MK，成为验证者需累计 >= 12000）")
	name := fs.String("name", "", "验证者名字（可选）")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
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
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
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
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxStake, "", valName, amount, fee, nonce, 0, nil))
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
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" {
		return fmt.Errorf("--key required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxUnstake, "", "", 0, fee, nonce, 0, nil))
	if err != nil {
		return err
	}
	fmt.Printf("退出交易已提交 tx_id=%s from=%s fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, *feeMK, tx.Nonce)
	fmt.Println("提示: 进入解绑期后不再出块/投票，期满质押币回到可用余额（解绑期见 /validators）")
	return submitTx(*nodeURL, tx)
}

func cmdDelegate(args []string) error {
	fs := flag.NewFlagSet("delegate", flag.ExitOnError)
	keyPath := fs.String("key", "", "委托人密钥文件")
	validator := fs.String("validator", "", "验证者地址")
	amountMK := fs.String("amount-mk", "", "委托金额（MK，最低 1）")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *validator == "" || *amountMK == "" {
		return fmt.Errorf("--key, --validator, --amount-mk required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	amount, err := parseMK(*amountMK)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxDelegate, *validator, "", amount, fee, nonce, 0, nil))
	if err != nil {
		return err
	}
	fmt.Printf("委托交易已提交 tx_id=%s from=%s validator=%s amount=%s MK fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, tx.To, *amountMK, *feeMK, tx.Nonce)
	fmt.Println("提示: 收益按验证者佣金扣除后按份额分配，记为可领取收益（claim 领取）；验证者双签被罚时委托同比例共担")
	return submitTx(*nodeURL, tx)
}

func cmdUndelegate(args []string) error {
	fs := flag.NewFlagSet("undelegate", flag.ExitOnError)
	keyPath := fs.String("key", "", "委托人密钥文件")
	validator := fs.String("validator", "", "验证者地址")
	amountMK := fs.String("amount-mk", "", "取消委托金额（MK）")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *validator == "" || *amountMK == "" {
		return fmt.Errorf("--key, --validator, --amount-mk required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	amount, err := parseMK(*amountMK)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxUndelegate, *validator, "", amount, fee, nonce, 0, nil))
	if err != nil {
		return err
	}
	fmt.Printf("取消委托交易已提交 tx_id=%s from=%s validator=%s amount=%s MK fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, tx.To, *amountMK, *feeMK, tx.Nonce)
	fmt.Println("提示: 进入解绑期（默认7天），期间无收益，期满回到可用余额；已累积收益可随时 claim")
	return submitTx(*nodeURL, tx)
}

func cmdRedelegate(args []string) error {
	fs := flag.NewFlagSet("redelegate", flag.ExitOnError)
	keyPath := fs.String("key", "", "委托人密钥文件")
	fromValidator := fs.String("from-validator", "", "源验证者地址（当前委托所在）")
	toValidator := fs.String("to-validator", "", "目标验证者地址")
	amountMK := fs.String("amount-mk", "", "转委托金额（MK，最低 1，全额转走可例外）")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *fromValidator == "" || *toValidator == "" || *amountMK == "" {
		return fmt.Errorf("--key, --from-validator, --to-validator, --amount-mk required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	amount, err := parseMK(*amountMK)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewRedelegateTx(key, *fromValidator, *toValidator, amount, fee, nonce))
	if err != nil {
		return err
	}
	fmt.Printf("转委托交易已提交 tx_id=%s from=%s src=%s dst=%s amount=%s MK fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, tx.SrcValidator, tx.To, *amountMK, *feeMK, tx.Nonce)
	fmt.Println("提示: 不经解绑期立即生效；转入后冷却期（默认7天）内不得再从目标验证者转出；源验证者处已累积收益保留可 claim")
	return submitTx(*nodeURL, tx)
}

func cmdAutoCompound(args []string) error {
	fs := flag.NewFlagSet("auto-compound", flag.ExitOnError)
	keyPath := fs.String("key", "", "委托人密钥文件")
	validator := fs.String("validator", "", "验证者地址（委托所在）")
	enable := fs.Bool("enable", false, "开启自动复投")
	disable := fs.Bool("disable", false, "关闭自动复投")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *validator == "" || *enable == *disable {
		return fmt.Errorf("--key, --validator and exactly one of --enable/--disable required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewSetAutoCompoundTx(key, *validator, *enable, fee, nonce))
	if err != nil {
		return err
	}
	fmt.Printf("自动复投开关交易已提交 tx_id=%s from=%s validator=%s enabled=%v fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, tx.To, *enable, *feeMK, tx.Nonce)
	fmt.Println("提示: 开启后该验证者处可领取收益达到阈值（默认1 MK）时自动转为新增委托；关闭后收益照常 claim")
	return submitTx(*nodeURL, tx)
}

func cmdClaim(args []string) error {
	fs := flag.NewFlagSet("claim", flag.ExitOnError)
	keyPath := fs.String("key", "", "领取人密钥文件")
	validator := fs.String("validator", "", "只领取该验证者处的收益（空=全部）")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" {
		return fmt.Errorf("--key required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxClaim, *validator, "", 0, fee, nonce, 0, nil))
	if err != nil {
		return err
	}
	fmt.Printf("领取收益交易已提交 tx_id=%s from=%s validator=%s fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, *validator, *feeMK, tx.Nonce)
	return submitTx(*nodeURL, tx)
}

func cmdSetCommission(args []string) error {
	fs := flag.NewFlagSet("set-commission", flag.ExitOnError)
	keyPath := fs.String("key", "", "验证者密钥文件")
	commissionPct := fs.String("commission-pct", "", "新佣金百分比（0-50，如 10 或 12.5）")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *commissionPct == "" {
		return fmt.Errorf("--key, --commission-pct required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	// 百分比转基点：复用 parseMK 的小数解析（x% = x*100 bps，parseMK 返回 x*1e6）
	pctUMK, err := parseMK(*commissionPct)
	if err != nil {
		return err
	}
	commissionBps := pctUMK / 10000
	if commissionBps < 0 || commissionBps > 5000 {
		return fmt.Errorf("commission must be 0..50%%")
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxSetCommission, "", "", 0, fee, nonce, commissionBps, nil))
	if err != nil {
		return err
	}
	fmt.Printf("佣金调整交易已提交 tx_id=%s validator=%s commission=%s%% (%d bps) fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, *commissionPct, commissionBps, *feeMK, tx.Nonce)
	fmt.Println("提示: 佣金变更延迟生效（默认100块），防钓鱼式突然涨佣金")
	return submitTx(*nodeURL, tx)
}

func cmdUnjail(args []string) error {
	fs := flag.NewFlagSet("unjail", flag.ExitOnError)
	keyPath := fs.String("key", "", "被监禁验证者密钥文件")
	feeMK := fs.String("fee-mk", "", "手续费（MK；空=按节点当前基础费自动出价）")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" {
		return fmt.Errorf("--key required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	fee, err := resolveFeeUMK(*nodeURL, *feeMK)
	if err != nil {
		return err
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxUnjail, "", "", 0, fee, nonce, 0, nil))
	if err != nil {
		return err
	}
	fmt.Printf("unjail 交易已提交 tx_id=%s from=%s fee=%s MK nonce=%d\n",
		tx.ID(), tx.From, *feeMK, tx.Nonce)
	fmt.Println("提示: 监禁期满且质押仍 >= 12000 MK 才会回归活跃集（集变更延迟生效）")
	return submitTx(*nodeURL, tx)
}

// cmdEvidence 手动提交双签证据（节点检测到双签时会自动提交，此命令供手动举报）。
// 证据文件为 DoubleSignEvidence 的 JSON。免手续费，举报人得罚没额 10%。
func cmdEvidence(args []string) error {
	fs := flag.NewFlagSet("evidence", flag.ExitOnError)
	keyPath := fs.String("key", "", "举报人密钥文件")
	evPath := fs.String("evidence", "", "双签证据 JSON 文件")
	nodeURL := fs.String("node", "http://127.0.0.1:27656", "节点 API 地址")
	fs.Parse(args)
	if *keyPath == "" || *evPath == "" {
		return fmt.Errorf("--key, --evidence required")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*evPath)
	if err != nil {
		return err
	}
	var ev node.DoubleSignEvidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	if ev.ChainID == "" {
		cid, err := fetchChainID(*nodeURL)
		if err != nil {
			return err
		}
		ev.ChainID = cid
	}
	if err := ev.Verify(); err != nil {
		return fmt.Errorf("证据验签失败: %w", err)
	}
	nonce, err := fetchNonce(*nodeURL, key.Address)
	if err != nil {
		return err
	}
	tx, err := signForNode(*nodeURL, key, node.NewUnsignedTx(key, node.TxEvidence, "", "", 0, 0, nonce, 0, &ev))
	if err != nil {
		return err
	}
	fmt.Printf("证据交易已提交 tx_id=%s reporter=%s validator=%s height=%d round=%d kind=%s（免手续费）\n",
		tx.ID(), tx.From, ev.Validator, ev.Height, *ev.Round, ev.Kind)
	return submitTx(*nodeURL, tx)
}

// cmdSendVote 测试工具：向某节点 P2P 端口发送一笔本密钥签名的投票。
// ⚠️ 用验证者密钥对同一高度同一轮次签两个不同哈希 = 双签，会被罚没
// 5% 并除名，仅供测试网演练罚没流程，勿在正式验证者密钥上使用。
// 不同轮次投不同哈希是正常改投，不构成双签。
func cmdSendVote(args []string) error {
	fs := flag.NewFlagSet("send-vote", flag.ExitOnError)
	keyPath := fs.String("key", "", "投票者密钥文件")
	peer := fs.String("peer", "", "目标节点 P2P 地址，如 127.0.0.1:26656")
	height := fs.Int64("height", 0, "投票高度")
	round := fs.Int64("round", 0, "投票轮次（双签判定同高度同轮次）")
	hash := fs.String("hash", "", "投票的区块哈希（hex）")
	chainID := fs.String("chain-id", types.ChainID, "链ID（测试网 mapk-testnet-1 / 主网 mapk-mainnet-1）")
	fs.Parse(args)
	if *keyPath == "" || *peer == "" || *height <= 0 || *round < 0 || *hash == "" {
		return fmt.Errorf("--key, --peer, --height, --hash required (--round >= 0)")
	}
	key, err := node.LoadKey(*keyPath)
	if err != nil {
		return err
	}
	v := &node.Vote{ChainID: *chainID, Height: *height, Round: *round, BlockHash: *hash, Voter: key.Address,
		PubKeyHex: key.PubKeyHex, MLDSAPubKeyHex: key.MLDSAPubHex}
	edSig, mlSig, err := key.SignHybrid(v.SignBytes())
	if err != nil {
		return err
	}
	v.SigHex, v.MLDSASigHex = edSig, mlSig
	if err := node.SendVoteToPeer(key, *chainID, *peer, v); err != nil {
		return err
	}
	fmt.Printf("投票已发送（已完成节点双签握手）voter=%s height=%d round=%d hash=%s -> %s\n", key.Address, *height, *round, *hash, *peer)
	return nil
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
