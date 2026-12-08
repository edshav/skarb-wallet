package libwallet

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// Turn-on refusals, for the UI to name.
var (
	ErrTradingNotAvailable       = errors.New("trading_not_available")
	ErrTradingSetUp              = errors.New("trading_already_set_up")
	ErrTradingTurningOn          = errors.New("trading_turning_on")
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

// The stages of the DEX login at start, for StartTrading's stage callback.
const (
	TradingStageLogin       = "login"
	TradingStageCredentials = "credentials"
	TradingStageWallets     = "wallets"
	TradingStageSwaps       = "swaps"
	TradingStageServer      = "server"
)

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
