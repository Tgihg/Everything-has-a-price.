// SPDX-License-Identifier: MIT
pragma solidity 0.8.28;

/// @title MAPK 管理账户 (MapkAccount)
/// @notice 公开托管账户：任何人可存入受支持的代币，每人只能取出自己存入的部分。
///         部署者（owner）不能动用任何用户已记账的资金：
///         - owner 只能暂停新的存入，取款永远不能被暂停；
///         - owner 只能救援「未记账的超出部分」（例如直接转账误入合约的代币），
///           救援上限 = 合约实际余额 - 全部用户记账总额；
///         - 合约不可升级，受支持代币在部署时固定，之后不能增删。
///         存入按实际到账数量记账，因此带转账税/手续费的代币也按到账数入账；
///         取出时若代币本身收税，到手数量会少于取出数量（把本合约加入该代币
///         的白名单/免税名单后可免税）。
interface IERC20Minimal {
    function balanceOf(address account) external view returns (uint256);
    function transfer(address to, uint256 amount) external returns (bool);
    function transferFrom(address from, address to, uint256 amount) external returns (bool);
}

contract MapkAccount {
    address public owner;
    address public pendingOwner;
    bool public depositsPaused;

    address[] public supportedTokenList;
    mapping(address => bool) public isSupported;
    /// @notice user => token => 记账余额
    mapping(address => mapping(address => uint256)) public accountBalance;
    /// @notice token => 全部用户记账总额
    mapping(address => uint256) public totalCredited;

    uint256 private _lock = 1;

    event Deposited(address indexed user, address indexed token, uint256 requested, uint256 received);
    event Withdrawn(address indexed user, address indexed token, uint256 amount);
    event DepositsPausedSet(bool paused);
    event ExcessRescued(address indexed token, address indexed to, uint256 amount);
    event NativeRescued(address indexed to, uint256 amount);
    event OwnershipTransferStarted(address indexed oldOwner, address indexed newOwner);
    event OwnershipTransferred(address indexed oldOwner, address indexed newOwner);

    modifier onlyOwner() {
        require(msg.sender == owner, "not owner");
        _;
    }

    modifier nonReentrant() {
        require(_lock == 1, "reentrant");
        _lock = 2;
        _;
        _lock = 1;
    }

    constructor(address[] memory tokens) {
        require(tokens.length > 0 && tokens.length <= 16, "bad token count");
        owner = msg.sender;
        for (uint256 i = 0; i < tokens.length; i++) {
            address t = tokens[i];
            require(t != address(0), "zero token");
            require(!isSupported[t], "duplicate token");
            isSupported[t] = true;
            supportedTokenList.push(t);
        }
        emit OwnershipTransferred(address(0), msg.sender);
    }

    function supportedTokens() external view returns (address[] memory) {
        return supportedTokenList;
    }

    /// @notice 存入代币到自己的账户。需要先对本合约 approve。
    /// @return received 实际到账并记账的数量（扣除代币自身转账税后）。
    function deposit(address token, uint256 amount) external nonReentrant returns (uint256 received) {
        require(!depositsPaused, "deposits paused");
        require(isSupported[token], "token not supported");
        require(amount > 0, "zero amount");
        uint256 before = IERC20Minimal(token).balanceOf(address(this));
        _safeTransferFrom(token, msg.sender, address(this), amount);
        received = IERC20Minimal(token).balanceOf(address(this)) - before;
        require(received > 0, "nothing received");
        accountBalance[msg.sender][token] += received;
        totalCredited[token] += received;
        emit Deposited(msg.sender, token, amount, received);
    }

    /// @notice 取出自己账户里的代币，只能取自己的。
    function withdraw(address token, uint256 amount) external nonReentrant {
        require(isSupported[token], "token not supported");
        require(amount > 0, "zero amount");
        uint256 bal = accountBalance[msg.sender][token];
        require(bal >= amount, "insufficient balance");
        accountBalance[msg.sender][token] = bal - amount;
        totalCredited[token] -= amount;
        _safeTransfer(token, msg.sender, amount);
        emit Withdrawn(msg.sender, token, amount);
    }

    /// @notice 取出自己在某个代币下的全部余额。
    function withdrawAll(address token) external nonReentrant returns (uint256 amount) {
        require(isSupported[token], "token not supported");
        amount = accountBalance[msg.sender][token];
        require(amount > 0, "nothing to withdraw");
        accountBalance[msg.sender][token] = 0;
        totalCredited[token] -= amount;
        _safeTransfer(token, msg.sender, amount);
        emit Withdrawn(msg.sender, token, amount);
    }

    /// @notice 部署者只能暂停新存入；取款不受影响，任何时候都能取。
    function setDepositsPaused(bool paused) external onlyOwner {
        depositsPaused = paused;
        emit DepositsPausedSet(paused);
    }

    /// @notice 救援未记账的超出部分（误转入合约的代币）。
    ///         对受支持代币，上限为实际余额减去全部用户记账总额，
    ///         因此永远动不了用户已记账的资金。
    function rescueExcess(address token, address to, uint256 amount) external onlyOwner nonReentrant {
        require(to != address(0), "zero to");
        require(amount > 0, "zero amount");
        uint256 bal = IERC20Minimal(token).balanceOf(address(this));
        uint256 credited = isSupported[token] ? totalCredited[token] : 0;
        require(bal >= credited && amount <= bal - credited, "exceeds uncredited excess");
        _safeTransfer(token, to, amount);
        emit ExcessRescued(token, to, amount);
    }

    /// @notice 本合约不记账原生币，误转入的原生币可由部署者救援。
    function rescueNative(address to, uint256 amount) external onlyOwner nonReentrant {
        require(to != address(0), "zero to");
        require(amount > 0 && amount <= address(this).balance, "bad amount");
        (bool ok, ) = to.call{value: amount}("");
        require(ok, "native transfer failed");
        emit NativeRescued(to, amount);
    }

    function transferOwnership(address newOwner) external onlyOwner {
        require(newOwner != address(0), "zero owner");
        pendingOwner = newOwner;
        emit OwnershipTransferStarted(owner, newOwner);
    }

    function acceptOwnership() external {
        require(msg.sender == pendingOwner, "not pending owner");
        emit OwnershipTransferred(owner, msg.sender);
        owner = msg.sender;
        pendingOwner = address(0);
    }

    receive() external payable {}

    function _safeTransfer(address token, address to, uint256 amount) internal {
        (bool ok, bytes memory data) = token.call(
            abi.encodeWithSelector(IERC20Minimal.transfer.selector, to, amount)
        );
        require(ok && (data.length == 0 || abi.decode(data, (bool))), "transfer failed");
    }

    function _safeTransferFrom(address token, address from, address to, uint256 amount) internal {
        (bool ok, bytes memory data) = token.call(
            abi.encodeWithSelector(IERC20Minimal.transferFrom.selector, from, to, amount)
        );
        require(ok && (data.length == 0 || abi.decode(data, (bool))), "transferFrom failed");
    }
}
