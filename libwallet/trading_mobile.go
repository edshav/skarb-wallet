//go:build android || ios

package libwallet

import (
	"errors"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// A mobile build has no trading: no DEX client is linked in.

type dexState struct{}

func (mgr *AssetsManager) TradingAvailable() bool { return false }

func (mgr *AssetsManager) TradingWalletID() int { return -1 }

func (mgr *AssetsManager) TurnOnTrading(walletID int, spendingPass, startupPass string, progress func(TradingProgress)) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) stopDEX() {}

func (mgr *AssetsManager) waitTurnOn() {}

func (mgr *AssetsManager) StartTrading(startupPass string, progress func(TradingProgress)) error {
	return nil
}

// ChangeSpendingPassphrase changes a wallet's spending passphrase: no wallet
// trades on mobile.
func (mgr *AssetsManager) ChangeSpendingPassphrase(walletID int, oldPass, newPass, startupPass string, passType int32) error {
	w := mgr.WalletWithID(walletID)
	if w == nil {
		return errors.New(utils.ErrNotExist)
	}
	return w.ChangePrivatePassphraseForWallet(oldPass, newPass, passType)
}

func (mgr *AssetsManager) guardStartupChange(oldPass, newPass string, newType int32) (undo, unlock func(), err error) {
	return func() {}, func() {}, nil
}

func (mgr *AssetsManager) setTradingGuard(wallet sharedW.Asset) {}

func (mgr *AssetsManager) CheckTradingReset(startupPass string) ([]TradingCoin, error) {
	return nil, nil
}

func (mgr *AssetsManager) ResetTrading(startupPass string) error { return nil }

func (mgr *AssetsManager) TradingDataInUse() (bool, error) { return false, nil }

func (mgr *AssetsManager) WipeNetworkData() error {
	err := ErrShutDown
	mgr.shutdownOnce.Do(func() {
		mgr.shutdown()
		err = mgr.RemoveRootDir()
	})
	return err
}

func (mgr *AssetsManager) resetForDelete(walletID int, privPass, startupPass string) error {
	return nil
}

func (mgr *AssetsManager) tradingOffForBadWallet(walletID int) error { return nil }

func (mgr *AssetsManager) TradingWalletDeleted() (bool, error) { return false, nil }
