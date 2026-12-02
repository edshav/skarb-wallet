package libwallet

import (
	"errors"
	"io"
	"os"
)

// Turn-on refusals, for the UI to name.
var (
	ErrTradingNotAvailable       = errors.New("trading_not_available")
	ErrTradingSetUp              = errors.New("trading_already_set_up")
	ErrTradingTurningOn          = errors.New("trading_turning_on")
	ErrWatchOnly                 = errors.New("trading_watch_only_wallet")
	ErrStartupPassphraseRequired = errors.New("trading_needs_startup_passphrase")
	ErrStartupPIN                = errors.New("trading_startup_pin")
)

// dexLogWriter takes the DEX client's log.
var dexLogWriter io.Writer = os.Stdout

// UseDEXLogWriter sets where the DEX client logs.
func UseDEXLogWriter(w io.Writer) { dexLogWriter = w }
