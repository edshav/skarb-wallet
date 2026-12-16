//go:build android || ios

package libwallet

func (mgr *AssetsManager) TradingBondStatus() (*BondStatus, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) PostFirstBond(symbol string, atoms uint64, startupPass string) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) SetBondRenewal(on bool, symbol string, atoms uint64) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) SetBondCoin(symbol string, atoms uint64) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) CoverPenalties(penalties uint16, symbol string, atoms uint64) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) SetVARDEXAccountDisabled(disabled bool, startupPass string) error {
	return ErrTradingNotAvailable
}
