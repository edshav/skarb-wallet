//go:build android || ios

package libwallet

func (mgr *AssetsManager) TradingCoins() []string { return nil }

func (mgr *AssetsManager) TradingRunning() bool { return false }

func (mgr *AssetsManager) TradingCoinWallet(symbol string) (*CoinWallet, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinNextAddress(symbol string) (string, error) {
	return "", ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinSendFee(symbol, address string, atoms uint64, subtract bool) (uint64, bool, error) {
	return 0, false, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinSend(symbol, address string, atoms uint64, subtract bool, startupPass string) (string, error) {
	return "", ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinTxs(symbol string, n int, before string) ([]CoinTx, error) {
	return nil, ErrTradingNotAvailable
}
