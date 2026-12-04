package libwallet

import (
	"errors"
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
