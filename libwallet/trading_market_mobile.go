//go:build android || ios

package libwallet

func (mgr *AssetsManager) TradingMarkets() (markets []TradingMarket, account bool, err error) {
	return nil, false, ErrTradingNotAvailable
}

func (mgr *AssetsManager) OpenTradingBook(baseID, quoteID uint32, changed func()) (TradingBook, error) {
	return nil, ErrTradingNotAvailable
}
