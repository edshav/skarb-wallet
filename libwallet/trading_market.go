package libwallet

import (
	"errors"
	"time"
)

// ErrTradingBookClosed: core closed the order book's feed, as when the
// account is disabled; it can be opened again.
var ErrTradingBookClosed = errors.New("trading_book_closed")

// TradingMarket is a market of the VARDEX server. Amounts are in atoms, rates
// in atoms of the quote coin per whole base coin.
type TradingMarket struct {
	Base, Quote       string
	BaseID, QuoteID   uint32
	LotSize, RateStep uint64
	Spot              *TradingSpot // nil: no trades yet
}

// Name is the market's, as "VAR/BTC".
func (m *TradingMarket) Name() string { return m.Base + "/" + m.Quote }

// TradingSpot is a market's last price and its last 24 hours.
type TradingSpot struct {
	Rate          uint64
	High24, Low24 uint64 // 0: none known
	Vol24         uint64 // in the base coin
	QuoteVol24    uint64 // Vol24 at Rate, in the quote coin
	Change24      float64
	Stamp         time.Time // when the server sent these
}

// BookOrder is an order in a market's book.
type BookOrder struct {
	Rate, Qty uint64
}

// TradingBook is a market's order book, kept up to date until Close.
type TradingBook interface {
	// Best is the n best orders of each side, best first.
	Best(n int) (asks, bids []BookOrder, err error)
	Close()
}
