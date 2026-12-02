//go:build android || ios

package libwallet

import sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"

// A mobile build has no trading: no DEX client is linked in.

type dexState struct{}

func (mgr *AssetsManager) TradingAvailable() bool { return false }

func (mgr *AssetsManager) TradingWalletID() int { return -1 }

func (mgr *AssetsManager) TurnOnTrading(walletID int, spendingPass, startupPass string) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) stopDEX() {}

func (mgr *AssetsManager) StartTrading(startupPass string, stage func(string)) error { return nil }

func (mgr *AssetsManager) guardStartupChange(oldPass, newPass string, newType int32) (func(), error) {
	return func() {}, nil
}

func (mgr *AssetsManager) setTradingGuard(wallet sharedW.Asset) {}
