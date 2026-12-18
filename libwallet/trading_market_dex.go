//go:build !android && !ios

package libwallet

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/orderbook"
	"decred.org/dcrdex/dex/calc"
)

// TradingMarkets lists the VARDEX server's markets between coins core has a
// wallet for, VAR's first. account is false before the first bond, with the
// connection view-only. With the server out of reach it is ErrTradingNoServer,
// with the markets as last known, if any.
func (mgr *AssetsManager) TradingMarkets() (markets []TradingMarket, account bool, err error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, false, ErrTradingNotRunning
	}
	x, err := c.Exchange(vardexHosts[mgr.NetType()])
	if err != nil {
		return nil, false, ErrTradingNoServer // no record of it yet
	}
	markets = tradingMarkets(x, func(id uint32) bool { return c.WalletState(id) != nil })
	if len(x.Markets) == 0 || x.ConnectionStatus != comms.Connected {
		err = ErrTradingNoServer
	}
	return markets, !x.ViewOnly, err
}

// tradingMarkets maps core's markets between coins held.
func tradingMarkets(x *core.Exchange, held func(assetID uint32) bool) []TradingMarket {
	var markets []TradingMarket
	for _, m := range x.Markets {
		if !held(m.BaseID) || !held(m.QuoteID) {
			continue
		}
		tm := TradingMarket{
			Base: coinSymbol(m.BaseID), Quote: coinSymbol(m.QuoteID),
			BaseID: m.BaseID, QuoteID: m.QuoteID,
			LotSize: m.LotSize, RateStep: m.RateStep,
		}
		if s := m.SpotPrice; s != nil && s.Rate > 0 {
			tm.Spot = &TradingSpot{
				Rate: s.Rate, High24: s.High24, Low24: s.Low24,
				Vol24: s.Vol24, QuoteVol24: calc.BaseToQuote(s.Rate, s.Vol24),
				Change24: s.Change24, Stamp: time.UnixMilli(int64(s.Stamp)),
			}
		}
		markets = append(markets, tm)
	}
	slices.SortFunc(markets, func(a, b TradingMarket) int {
		if aVAR, bVAR := a.BaseID == mon.BipID, b.BaseID == mon.BipID; aVAR != bVAR {
			if aVAR {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name(), b.Name())
	})
	return markets
}

// OpenTradingBook opens the market's order book. changed runs after each
// change, from another goroutine, until Close.
func (mgr *AssetsManager) OpenTradingBook(baseID, quoteID uint32, changed func()) (TradingBook, error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	ob, feed, err := c.SyncBook(vardexHosts[mgr.NetType()], baseID, quoteID)
	if err != nil {
		log.Errorf("Opening the order book of %s/%s: %.200q", coinSymbol(baseID), coinSymbol(quoteID), err) // it can be the server's text
		return nil, err
	}
	b := &tradingBook{ob: ob, feed: feed, done: make(chan struct{})}
	go b.run(changed)
	return b, nil
}

type tradingBook struct {
	ob     *orderbook.OrderBook
	feed   core.BookFeed
	close  sync.Once
	done   chan struct{}
	closed atomic.Bool // by core
}

// run reports the feed's updates. Core drops those a full feed cannot take,
// so it reads all that wait before each report.
func (b *tradingBook) run(changed func()) {
	for {
		select {
		case <-b.done: // core does not close the channel of a feed closed here
			return
		case _, ok := <-b.feed.Next():
			for ok && len(b.feed.Next()) > 0 {
				_, ok = <-b.feed.Next()
			}
			if !ok {
				b.closed.Store(true)
			}
			changed()
			if !ok {
				return
			}
		}
	}
}

func (b *tradingBook) Best(n int) (asks, bids []BookOrder, err error) {
	if b.closed.Load() {
		return nil, nil, ErrTradingBookClosed
	}
	side := func(sell bool) []BookOrder {
		ords, _, e := b.ob.BestNOrders(n, sell)
		if e != nil {
			err = e
		}
		best := make([]BookOrder, len(ords))
		for i, o := range ords {
			best[i] = BookOrder{Rate: o.Rate, Qty: o.Quantity}
		}
		return best
	}
	asks, bids = side(true), side(false)
	return asks, bids, err
}

func (b *tradingBook) Close() {
	b.close.Do(func() {
		close(b.done)
		b.feed.Close()
	})
}
