// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

/// @title MAPK 管理账户（理财托管版）
/// @notice 任何人可存入 MAPK / MK / NYMK，按份额记账，理财收益与亏损按份额分摊。
///         管理者（部署者）可以把资金转去【白名单理财合约】（初始为 MAPK 质押
///         一号池、二号池），但不能转到个人钱包；新增理财合约要提前公示 7 天。
///         用户可在账户内按市场价兑换三种代币，兑换流动性来自管理者注入的
///         兑换储备与兑换手续费，不动用其他用户的份额。
///         合约可升级，但升级要提前公示 7 天，用户可在生效前退出。
///         NYMK 价格直接读其合约公式价；MAPK / MK 价格由管理者按市场价更新，
///         单次变动上限 20%、间隔至少 1 小时，超过 24 小时未更新则暂停兑换。
interface IERC20M {
    function balanceOf(address account) external view returns (uint256);
    function transfer(address to, uint256 amount) external returns (bool);
    function transferFrom(address from, address to, uint256 amount) external returns (bool);
    function approve(address spender, uint256 amount) external returns (bool);
}
interface IStakingStrategy {
    function stake(uint256 amount) external;
    function withdraw(uint256 amount) external;
    function claim() external;
    function staked(address user) external view returns (uint256);
    function earned(address user) external view returns (uint256);
}
interface INymkPrice { function currentPrice() external view returns (uint256); }

contract MapkManagedAccount {
    uint256 public constant VIRTUAL = 1e6;
    uint256 public constant TIMELOCK = 7 days;
    uint256 public constant PRICE_MAX_AGE = 24 hours;
    uint256 public constant PRICE_MIN_INTERVAL = 1 hours;
    uint256 public constant MAX_PRICE_MOVE_BPS = 2000; // 20%
    uint256 public constant MAX_SWAP_FEE_BPS = 100;    // 1%

    bool public initialized;
    address public manager;
    address public pendingManager;
    address public nymk;
    bool public depositsPaused;
    uint256 public swapFeeBps = 30; // 0.3%

    address[] public tokenList;
    mapping(address => bool) public isSupported;
    mapping(address => mapping(address => uint256)) public shares; // user => token => shares
    mapping(address => uint256) public totalShares;                 // token => shares
    mapping(address => uint256) public totalDeployed;               // token => principal in strategies
    mapping(address => uint256) public deployedIn;                  // strategy => principal
    mapping(address => address) public strategyToken;               // strategy => token
    mapping(address => bool) public isStrategy;
    mapping(address => address[]) internal _strategiesOf;           // token => strategies
    mapping(address => uint256) public priceUsd;                    // token => USD price * 1e18
    mapping(address => uint256) public priceUpdatedAt;

    struct Proposal { address token; address strategy; uint256 eta; bool exists; }
    Proposal public strategyProposal;

    uint256 private _lock = 1;

    event Deposited(address indexed user, address indexed token, uint256 received, uint256 sharesMinted);
    event Withdrawn(address indexed user, address indexed token, uint256 amount, uint256 sharesBurned);
    event Swapped(address indexed user, address indexed tokenIn, address indexed tokenOut, uint256 amountIn, uint256 amountOut);
    event ReserveSeeded(address indexed token, uint256 received, uint256 sharesMinted);
    event ReserveWithdrawn(address indexed token, uint256 amount);
    event Allocated(address indexed token, address indexed strategy, uint256 amount);
    event Deallocated(address indexed token, address indexed strategy, uint256 amount);
    event Harvested(address indexed strategy, uint256 amount);
    event PriceSet(address indexed token, uint256 priceUsd);
    event SwapFeeSet(uint256 feeBps);
    event DepositsPausedSet(bool paused);
    event StrategyProposed(address indexed token, address indexed strategy, uint256 eta);
    event StrategyAdded(address indexed token, address indexed strategy);
    event StrategyRemoved(address indexed strategy);
    event ManagerTransferStarted(address indexed oldManager, address indexed newManager);
    event ManagerTransferred(address indexed oldManager, address indexed newManager);

    modifier onlyManager() { require(msg.sender == manager, "not manager"); _; }
    modifier nonReentrant() { require(_lock == 1, "reentrant"); _lock = 2; _; _lock = 1; }

    constructor() { initialized = true; } // logic contract itself cannot be initialized

    function initialize(address manager_, address[] memory tokens, address nymk_, address[] memory mapkStrategies) external {
        require(!initialized, "already initialized");
        require(manager_ != address(0), "zero manager");
        require(tokens.length == 3, "need 3 tokens");
        initialized = true;
        _lock = 1;
        swapFeeBps = 30;
        manager = manager_;
        nymk = nymk_;
        for (uint256 i = 0; i < tokens.length; i++) {
            require(tokens[i] != address(0) && !isSupported[tokens[i]], "bad token");
            isSupported[tokens[i]] = true;
            tokenList.push(tokens[i]);
        }
        require(isSupported[nymk_], "nymk not in tokens");
        for (uint256 i = 0; i < mapkStrategies.length; i++) {
            _addStrategy(tokens[0], mapkStrategies[i]);
        }
        emit ManagerTransferred(address(0), manager_);
    }

    // ---------- views ----------
    function supportedTokens() external view returns (address[] memory) { return tokenList; }
    function strategiesOf(address token) external view returns (address[] memory) { return _strategiesOf[token]; }
    function idleBalance(address token) public view returns (uint256) { return IERC20M(token).balanceOf(address(this)); }
    function totalAssets(address token) public view returns (uint256) { return idleBalance(token) + totalDeployed[token]; }
    function convertToShares(address token, uint256 assets) public view returns (uint256) {
        return assets * (totalShares[token] + VIRTUAL) / (totalAssets(token) + VIRTUAL);
    }
    function convertToAssets(address token, uint256 shareAmt) public view returns (uint256) {
        return shareAmt * (totalAssets(token) + VIRTUAL) / (totalShares[token] + VIRTUAL);
    }
    function claimOf(address user, address token) public view returns (uint256) {
        return convertToAssets(token, shares[user][token]);
    }
    function reserveClaim(address token) public view returns (uint256) { return claimOf(address(this), token); }
    function priceOf(address token) public view returns (uint256) {
        if (token == nymk) return INymkPrice(nymk).currentPrice();
        return priceUsd[token];
    }
    function quoteSwap(address tokenIn, address tokenOut, uint256 amountIn) public view returns (uint256) {
        uint256 pIn = priceOf(tokenIn);
        uint256 pOut = priceOf(tokenOut);
        require(pIn > 0 && pOut > 0, "price not set");
        return amountIn * pIn / pOut * (10000 - swapFeeBps) / 10000;
    }

    // ---------- user actions ----------
    function deposit(address token, uint256 amount) external nonReentrant returns (uint256 minted) {
        require(!depositsPaused, "deposits paused");
        minted = _deposit(msg.sender, token, amount);
        emit Deposited(msg.sender, token, amount, minted);
    }

    function withdraw(address token, uint256 amount) external nonReentrant {
        require(isSupported[token], "token not supported");
        require(amount > 0, "zero amount");
        require(claimOf(msg.sender, token) >= amount, "insufficient claim");
        uint256 burn = _sharesForAssetsCeil(token, amount);
        require(shares[msg.sender][token] >= burn, "insufficient shares");
        shares[msg.sender][token] -= burn;
        totalShares[token] -= burn;
        _ensureIdle(token, amount);
        _safeTransfer(token, msg.sender, amount);
        emit Withdrawn(msg.sender, token, amount, burn);
    }

    function withdrawAll(address token) external nonReentrant returns (uint256 amount) {
        require(isSupported[token], "token not supported");
        uint256 userShares = shares[msg.sender][token];
        require(userShares > 0, "nothing to withdraw");
        amount = convertToAssets(token, userShares);
        shares[msg.sender][token] = 0;
        totalShares[token] -= userShares;
        _ensureIdle(token, amount);
        if (amount > idleBalance(token)) amount = idleBalance(token);
        _safeTransfer(token, msg.sender, amount);
        emit Withdrawn(msg.sender, token, amount, userShares);
    }

    /// @notice 账户内兑换：用自己在 tokenIn 的份额换 tokenOut 份额，
    ///         按市场价计算，流动性来自兑换储备（管理者注入 + 手续费）。
    function swap(address tokenIn, address tokenOut, uint256 amountIn, uint256 minOut)
        external nonReentrant returns (uint256 amountOut)
    {
        require(!depositsPaused, "swaps paused");
        require(isSupported[tokenIn] && isSupported[tokenOut] && tokenIn != tokenOut, "bad tokens");
        require(amountIn > 0, "zero amount");
        _requireFreshPrice(tokenIn);
        _requireFreshPrice(tokenOut);
        require(claimOf(msg.sender, tokenIn) >= amountIn, "insufficient claim");
        amountOut = quoteSwap(tokenIn, tokenOut, amountIn);
        require(amountOut >= minOut && amountOut > 0, "slippage");
        require(reserveClaim(tokenOut) >= amountOut, "insufficient swap reserve");
        uint256 inShares = _sharesForAssetsCeil(tokenIn, amountIn);
        require(shares[msg.sender][tokenIn] >= inShares, "insufficient shares");
        shares[msg.sender][tokenIn] -= inShares;
        shares[address(this)][tokenIn] += inShares;
        uint256 outShares = _sharesForAssetsCeil(tokenOut, amountOut);
        require(shares[address(this)][tokenOut] >= outShares, "insufficient reserve shares");
        shares[address(this)][tokenOut] -= outShares;
        shares[msg.sender][tokenOut] += outShares;
        emit Swapped(msg.sender, tokenIn, tokenOut, amountIn, amountOut);
    }

    // ---------- manager: reserve ----------
    function seedReserve(address token, uint256 amount) external onlyManager nonReentrant returns (uint256 minted) {
        minted = _deposit(address(this), token, amount);
        emit ReserveSeeded(token, amount, minted);
    }

    /// @notice 管理者只能取回自己的兑换储备（含手续费），动不了用户份额。
    function withdrawReserve(address token, uint256 amount) external onlyManager nonReentrant {
        require(isSupported[token] && amount > 0, "bad amount");
        require(reserveClaim(token) >= amount, "exceeds reserve");
        uint256 burn = _sharesForAssetsCeil(token, amount);
        require(shares[address(this)][token] >= burn, "insufficient reserve shares");
        shares[address(this)][token] -= burn;
        totalShares[token] -= burn;
        _ensureIdle(token, amount);
        _safeTransfer(token, manager, amount);
        emit ReserveWithdrawn(token, amount);
    }

    // ---------- manager: strategies ----------
    function allocate(address strategy, uint256 amount) external onlyManager nonReentrant {
        require(isStrategy[strategy], "strategy not whitelisted");
        address token = strategyToken[strategy];
        require(amount > 0 && idleBalance(token) >= amount, "insufficient idle");
        uint256 stakedBefore = IStakingStrategy(strategy).staked(address(this));
        _safeApprove(token, strategy, amount);
        IStakingStrategy(strategy).stake(amount);
        uint256 credited = IStakingStrategy(strategy).staked(address(this)) - stakedBefore;
        require(credited > 0, "nothing staked");
        deployedIn[strategy] += credited;
        totalDeployed[token] += credited;
        emit Allocated(token, strategy, credited);
    }

    function deallocate(address strategy, uint256 amount) external onlyManager nonReentrant {
        require(isStrategy[strategy], "strategy not whitelisted");
        _deallocate(strategy, amount);
    }

    /// @notice 领取理财收益回账户，任何人可调用，收益按份额归全体持有者。
    function harvest(address strategy) external nonReentrant returns (uint256 amount) {
        require(isStrategy[strategy], "strategy not whitelisted");
        address token = strategyToken[strategy];
        if (IStakingStrategy(strategy).earned(address(this)) == 0) return 0;
        uint256 before = idleBalance(token);
        IStakingStrategy(strategy).claim();
        amount = idleBalance(token) - before;
        emit Harvested(strategy, amount);
    }

    function proposeStrategy(address token, address strategy) external onlyManager {
        require(isSupported[token], "token not supported");
        require(strategy != address(0) && !isStrategy[strategy], "bad strategy");
        strategyProposal = Proposal(token, strategy, block.timestamp + TIMELOCK, true);
        emit StrategyProposed(token, strategy, block.timestamp + TIMELOCK);
    }

    function executeStrategyProposal() external onlyManager {
        Proposal memory p = strategyProposal;
        require(p.exists && block.timestamp >= p.eta, "timelock not passed");
        delete strategyProposal;
        _addStrategy(p.token, p.strategy);
    }

    function cancelStrategyProposal() external onlyManager { delete strategyProposal; }

    function removeStrategy(address strategy) external onlyManager {
        require(isStrategy[strategy] && deployedIn[strategy] == 0, "still deployed");
        isStrategy[strategy] = false;
        emit StrategyRemoved(strategy);
    }

    // ---------- manager: params ----------
    function setPrice(address token, uint256 newPrice) external onlyManager {
        require(isSupported[token] && token != nymk, "bad token");
        require(newPrice > 0, "zero price");
        uint256 old = priceUsd[token];
        if (old > 0) {
            require(block.timestamp >= priceUpdatedAt[token] + PRICE_MIN_INTERVAL, "price update too frequent");
            uint256 diff = newPrice > old ? newPrice - old : old - newPrice;
            require(diff * 10000 <= old * MAX_PRICE_MOVE_BPS, "price move too large");
        }
        priceUsd[token] = newPrice;
        priceUpdatedAt[token] = block.timestamp;
        emit PriceSet(token, newPrice);
    }

    function setSwapFee(uint256 feeBps) external onlyManager {
        require(feeBps <= MAX_SWAP_FEE_BPS, "fee too high");
        swapFeeBps = feeBps;
        emit SwapFeeSet(feeBps);
    }

    function setDepositsPaused(bool paused) external onlyManager {
        depositsPaused = paused;
        emit DepositsPausedSet(paused);
    }

    function transferManager(address newManager) external onlyManager {
        require(newManager != address(0), "zero manager");
        pendingManager = newManager;
        emit ManagerTransferStarted(manager, newManager);
    }

    function acceptManager() external {
        require(msg.sender == pendingManager, "not pending manager");
        emit ManagerTransferred(manager, msg.sender);
        manager = msg.sender;
        pendingManager = address(0);
    }

    /// @notice 救援不支持的代币（误转入）；受支持代币全部归份额持有者，不可救援。
    function rescueUnsupported(address token, address to, uint256 amount) external onlyManager nonReentrant {
        require(!isSupported[token], "supported token cannot be rescued");
        require(to != address(0) && amount > 0, "bad rescue");
        _safeTransfer(token, to, amount);
    }

    receive() external payable {}

    // ---------- internal ----------
    function _deposit(address beneficiary, address token, uint256 amount) internal returns (uint256 minted) {
        require(isSupported[token], "token not supported");
        require(amount > 0, "zero amount");
        uint256 assetsBefore = totalAssets(token);
        uint256 sharesBefore = totalShares[token];
        uint256 balBefore = idleBalance(token);
        _safeTransferFrom(token, msg.sender, address(this), amount);
        uint256 received = idleBalance(token) - balBefore;
        require(received > 0, "nothing received");
        minted = received * (sharesBefore + VIRTUAL) / (assetsBefore + VIRTUAL);
        require(minted > 0, "deposit too small");
        shares[beneficiary][token] += minted;
        totalShares[token] += minted;
    }

    function _sharesForAssetsCeil(address token, uint256 assets) internal view returns (uint256) {
        uint256 num = assets * (totalShares[token] + VIRTUAL);
        uint256 den = totalAssets(token) + VIRTUAL;
        return (num + den - 1) / den;
    }

    function _ensureIdle(address token, uint256 amount) internal {
        if (idleBalance(token) >= amount) return;
        address[] storage list = _strategiesOf[token];
        for (uint256 i = 0; i < list.length && idleBalance(token) < amount; i++) {
            address s = list[i];
            if (!isStrategy[s] || deployedIn[s] == 0) continue;
            uint256 need = amount - idleBalance(token);
            _deallocate(s, need > deployedIn[s] ? deployedIn[s] : need);
        }
        require(idleBalance(token) >= amount, "liquidity in strategies, try later");
    }

    function _deallocate(address strategy, uint256 amount) internal {
        address token = strategyToken[strategy];
        require(amount > 0 && deployedIn[strategy] >= amount, "bad amount");
        uint256 balBefore = idleBalance(token);
        IStakingStrategy(strategy).withdraw(amount);
        uint256 received = idleBalance(token) - balBefore;
        deployedIn[strategy] -= amount;
        totalDeployed[token] -= amount;
        emit Deallocated(token, strategy, received);
    }

    function _addStrategy(address token, address strategy) internal {
        require(strategy != address(0) && !isStrategy[strategy], "bad strategy");
        isStrategy[strategy] = true;
        strategyToken[strategy] = token;
        _strategiesOf[token].push(strategy);
        emit StrategyAdded(token, strategy);
    }

    function _requireFreshPrice(address token) internal view {
        if (token == nymk) return;
        require(priceUsd[token] > 0, "price not set");
        require(block.timestamp <= priceUpdatedAt[token] + PRICE_MAX_AGE, "price stale");
    }

    function _safeTransfer(address token, address to, uint256 amount) internal {
        (bool ok, bytes memory data) = token.call(abi.encodeWithSelector(IERC20M.transfer.selector, to, amount));
        require(ok && (data.length == 0 || abi.decode(data, (bool))), "transfer failed");
    }
    function _safeTransferFrom(address token, address from, address to, uint256 amount) internal {
        (bool ok, bytes memory data) = token.call(abi.encodeWithSelector(IERC20M.transferFrom.selector, from, to, amount));
        require(ok && (data.length == 0 || abi.decode(data, (bool))), "transferFrom failed");
    }
    function _safeApprove(address token, address spender, uint256 amount) internal {
        (bool ok, bytes memory data) = token.call(abi.encodeWithSelector(IERC20M.approve.selector, spender, amount));
        require(ok && (data.length == 0 || abi.decode(data, (bool))), "approve failed");
    }
}

/// @notice 代理合约：升级必须提前公示 7 天，期间用户可退出。
contract MapkAccountProxy {
    // EIP-1967 slots
    bytes32 private constant IMPL_SLOT = 0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc;
    bytes32 private constant ADMIN_SLOT = 0xb53127684a568b3173ae13b9f8a6016e243e63b6e8ee1178d6a717850b5d6103;
    bytes32 private constant PENDING_IMPL_SLOT = keccak256("mapk.account.pendingImplementation");
    bytes32 private constant UPGRADE_ETA_SLOT = keccak256("mapk.account.upgradeEta");
    uint256 public constant UPGRADE_TIMELOCK = 7 days;

    event Upgraded(address indexed implementation);
    event UpgradeProposed(address indexed implementation, uint256 eta);
    event UpgradeCancelled(address indexed implementation);

    constructor(address implementation_, bytes memory initData) {
        require(implementation_ != address(0), "zero impl");
        _setSlot(IMPL_SLOT, implementation_);
        _setSlot(ADMIN_SLOT, msg.sender);
        if (initData.length > 0) {
            (bool ok, bytes memory ret) = implementation_.delegatecall(initData);
            if (!ok) { assembly { revert(add(ret, 32), mload(ret)) } }
        }
        emit Upgraded(implementation_);
    }

    function implementation() public view returns (address) { return _getSlot(IMPL_SLOT); }
    function admin() public view returns (address) { return _getSlot(ADMIN_SLOT); }
    function pendingImplementation() public view returns (address) { return _getSlot(PENDING_IMPL_SLOT); }
    function upgradeEta() public view returns (uint256) { return uint256(_getSlotRaw(UPGRADE_ETA_SLOT)); }

    function proposeUpgrade(address newImpl) external {
        require(msg.sender == admin(), "not admin");
        require(newImpl != address(0) && newImpl.code.length > 0, "bad impl");
        _setSlot(PENDING_IMPL_SLOT, newImpl);
        _setSlotRaw(UPGRADE_ETA_SLOT, bytes32(block.timestamp + UPGRADE_TIMELOCK));
        emit UpgradeProposed(newImpl, block.timestamp + UPGRADE_TIMELOCK);
    }

    function executeUpgrade() external {
        require(msg.sender == admin(), "not admin");
        address pending = pendingImplementation();
        require(pending != address(0) && block.timestamp >= upgradeEta(), "timelock not passed");
        _setSlot(IMPL_SLOT, pending);
        _setSlot(PENDING_IMPL_SLOT, address(0));
        _setSlotRaw(UPGRADE_ETA_SLOT, bytes32(0));
        emit Upgraded(pending);
    }

    function cancelUpgrade() external {
        require(msg.sender == admin(), "not admin");
        emit UpgradeCancelled(pendingImplementation());
        _setSlot(PENDING_IMPL_SLOT, address(0));
        _setSlotRaw(UPGRADE_ETA_SLOT, bytes32(0));
    }

    fallback() external payable {
        address impl = implementation();
        assembly {
            calldatacopy(0, 0, calldatasize())
            let result := delegatecall(gas(), impl, 0, calldatasize(), 0, 0)
            returndatacopy(0, 0, returndatasize())
            switch result
            case 0 { revert(0, returndatasize()) }
            default { return(0, returndatasize()) }
        }
    }
    receive() external payable {}

    function _getSlot(bytes32 slot) internal view returns (address a) {
        assembly { a := sload(slot) }
    }
    function _getSlotRaw(bytes32 slot) internal view returns (bytes32 v) {
        assembly { v := sload(slot) }
    }
    function _setSlot(bytes32 slot, address a) internal {
        assembly { sstore(slot, a) }
    }
    function _setSlotRaw(bytes32 slot, bytes32 v) internal {
        assembly { sstore(slot, v) }
    }
}
