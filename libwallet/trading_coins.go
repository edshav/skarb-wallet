package libwallet

import (
	"errors"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// ErrTradingAmountTooSmall refuses a BTC or LTC send whose recipient would
// get dust, or nothing once the fee is taken from the amount.
var ErrTradingAmountTooSmall = errors.New("trading_amount_too_small")

// ErrTradingInsufficientFunds refuses a BTC or LTC send the wallet's funds do
// not cover; the UI reads its text as its "Insufficient funds".
var ErrTradingInsufficientFunds = errors.New(utils.ErrInsufficientBalance)

// CoinWallet is one of core's BTC or LTC wallets, as its pages show it.
// Amounts are in atoms.
type CoinWallet struct {
	Symbol string
	// Available is spendable now. Locked holds OrderLocked, BondReserves and
	// any other coins the wallet locked; ContractLocked and BondLocked are
	// apart from all of them (core's WalletBalance).
	Available, Immature, Locked uint64
	OrderLocked, BondReserves   uint64
	ContractLocked, BondLocked  uint64
	Synced                      bool
	Blocks, TargetHeight        uint64
	Address                     string // the current deposit address
}

// Total is the wallet's whole balance: what core's balance parts add up to.
func (w *CoinWallet) Total() uint64 {
	return w.Available + w.Immature + w.Locked + w.ContractLocked + w.BondLocked
}

// CoinTx is one transaction of a coin's wallet.
type CoinTx struct {
	ID       string
	Received bool      // coins in: a receive, a redeem, a refund, a bond's refund
	Atoms    uint64    // the amount, fee apart
	Time     time.Time // zero while unmined
}
