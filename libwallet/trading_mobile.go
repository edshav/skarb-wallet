//go:build android || ios

package libwallet

// A mobile build has no trading: no DEX client is linked in.

type dexState struct{}

func (mgr *AssetsManager) TradingAvailable() bool { return false }

func (mgr *AssetsManager) TradingWalletID() int { return -1 }

func (mgr *AssetsManager) TurnOnTrading(walletID int, spendingPass, startupPass string) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) stopDEX() {}
