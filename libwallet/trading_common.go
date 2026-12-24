package libwallet

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// Turn-on refusals, for the UI to name.
var (
	ErrTradingNotAvailable = errors.New("trading_not_available")
	ErrTradingSetUp        = errors.New("trading_already_set_up")
	ErrTradingTurningOn    = errors.New(utils.ErrTradingTurningOn)
	// ErrTradingDataExists: the wipe is refused while core holds credentials.
	ErrTradingDataExists = errors.New("trading_data_exists")
	// ErrTradingDataCheck: the wipe's check failed, before any removal.
	ErrTradingDataCheck = errors.New("checking the trading data")
	// ErrShutDown: the wipe met a Shutdown that came first; nothing removed.
	ErrShutDown                  = errors.New("shut down")
	ErrWatchOnly                 = errors.New("trading_watch_only_wallet")
	ErrStartupPassphraseRequired = errors.New("trading_needs_startup_passphrase")
	ErrStartupPIN                = errors.New(utils.ErrTradingStartupPIN)
	ErrTradingWalletUnusable     = errors.New(utils.ErrTradingWalletUnusable)
	ErrStartupPassphraseInUse    = errors.New(utils.ErrStartupPassphraseInUse)
	ErrTradingAccountTickets     = errors.New(utils.ErrTradingAccountTickets)
	ErrTradingNotRunning         = errors.New(utils.ErrTradingNotRunning)
	ErrTradingNoBondReserve      = errors.New(utils.ErrTradingNoBondReserve)
	ErrTradingNoServer           = errors.New(utils.ErrTradingNoServer)

	// ErrTradingPasswordMismatch: the VAR wallet password the DEX stores did
	// not unlock the trading account, as after a crash during a spending
	// passphrase change; another change repairs it.
	ErrTradingPasswordMismatch = errors.New("the DEX's VAR wallet password did not unlock the trading account")
)

// The stages of a turn-on or a start, for TurnOnTrading's and StartTrading's
// progress callback. Login through Server are core's login.
const (
	TradingStageLogin       = "login"
	TradingStageCredentials = "credentials"
	TradingStageWallets     = "wallets"
	TradingStageSwaps       = "swaps"
	TradingStageServer      = "server"
	// TradingStageSync: core's wallets syncing, each in TradingProgress.Syncs.
	TradingStageSync = "sync"
	// TradingStageRestoring: restoring the VARDEX account (account discovery).
	TradingStageRestoring = "restoring"
	// TradingStageCancel: waiting, up to two minutes, before core stops, as
	// the VARDEX server may still ask it to finish a cancel its login sent.
	TradingStageCancel = "cancel"
)

// TradingProgress is one report of a turn-on or a start.
type TradingProgress struct {
	Stage string       // a TradingStage* value
	Syncs []WalletSync // with TradingStageSync only: each wallet waited for
}

// WalletSync is one of core's wallets as it syncs.
type WalletSync struct {
	Symbol   string  // VAR, BTC or LTC
	Progress float32 // 0 to 1
	Synced   bool
}

// dexLogWriter takes the DEX client's log.
var dexLogWriter io.Writer = os.Stdout

// UseDEXLogWriter sets where the DEX client logs.
func UseDEXLogWriter(w io.Writer) { dexLogWriter = w }

// TradingSendOverError refuses a VAR send from the trading account larger
// than core's available VAR, naming it.
type TradingSendOverError struct {
	Available int64 // atoms
}

func (e *TradingSendOverError) Error() string {
	return fmt.Sprintf("%s:%d", utils.ErrTradingSendOver, e.Available)
}

// TradingCoin is an amount of one coin core holds.
type TradingCoin struct {
	Symbol string // upper case: VAR, BTC, LTC
	Atoms  uint64
	// Unread: core has not opened the wallet, so its balance is not known.
	Unread bool
}

// TradingBond is a bond not refunded yet.
type TradingBond struct {
	Symbol      string
	Atoms       uint64
	RefundAfter time.Time // its lock time: core refunds it at its first check after
}

// TradingResetBlockedError refuses a reset of the trading data, or the delete
// of the trading wallet, naming each blocker.
type TradingResetBlockedError struct {
	Match  bool // a match core still swaps, redeems or refunds
	Booked bool // an order booked or placed, with no match active
	Bonds  []TradingBond
	// ServerUnreached: core lists no bond assets for the server, so it does not
	// refund a bond: it has not reached the server since it started. With the
	// account enabled, disabling it is a way out for the bonds too.
	ServerUnreached bool
	// Renewal: an enabled account has bond renewal on, so core may post a
	// bond while the reset runs, or core holds a BTC or LTC reserve for
	// renewal, which it does not send: turning renewal off is the way out,
	// with or without a bond held.
	Renewal bool
	// Disabled: no enabled account holds a bond, so core refunds the bonds
	// held without the server. It names nothing without Bonds.
	Disabled bool
	Balances []TradingCoin // BTC and LTC balances core can send out
	// NotOpened: coins of core's active orders whose wallet core did not
	// open, or holds but did not connect.
	NotOpened []string
	// Syncing: with trading off, core's BTC or LTC wallet has not synced, so
	// the check cannot read its balance yet; core keeps running for it.
	// With trading on that refusal is ErrTradingTurningOn alone.
	Syncing bool
}

func (e *TradingResetBlockedError) Error() string {
	return fmt.Sprintf("trading data in use: match %v, booked %v, %d bonds, renewal %v, disabled %v, server unreached %v, %d balances, not opened %v, syncing %v", e.Match, e.Booked, len(e.Bonds), e.Renewal, e.Disabled, e.ServerUnreached, len(e.Balances), e.NotOpened, e.Syncing)
}
