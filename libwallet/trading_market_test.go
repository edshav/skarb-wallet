//go:build !android && !ios

package libwallet

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/orderbook"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	"github.com/decred/slog"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// TestTradingMarkets: the server's markets between coins held, VAR's first;
// the volume in the quote coin at the last rate; a market with no trades has
// no spot.
func TestTradingMarkets(t *testing.T) {
	x := &core.Exchange{Markets: map[string]*core.Market{
		"a": {BaseID: btc.BipID, QuoteID: ltc.BipID, LotSize: 5},
		"b": {BaseID: mon.BipID, QuoteID: ltc.BipID, SpotPrice: &msgjson.Spot{}},
		"c": {BaseID: mon.BipID, QuoteID: btc.BipID, LotSize: 200e8, RateStep: 10, SpotPrice: &msgjson.Spot{
			Stamp: 1500, Rate: 2100, Change24: 0.05, Vol24: 1000e8, High24: 2200, Low24: 1900, BookVolume: 7,
		}},
		"d": {BaseID: mon.BipID, QuoteID: 60},
		"e": {BaseID: 60, QuoteID: btc.BipID},
	}}
	held := func(id uint32) bool { return id == mon.BipID || id == btc.BipID || id == ltc.BipID }
	want := []TradingMarket{
		{Base: "VAR", Quote: "BTC", BaseID: mon.BipID, QuoteID: btc.BipID, LotSize: 200e8, RateStep: 10, Spot: &TradingSpot{
			Rate: 2100, High24: 2200, Low24: 1900, Vol24: 1000e8, QuoteVol24: 2_100_000, Change24: 0.05, Stamp: time.UnixMilli(1500),
		}},
		{Base: "VAR", Quote: "LTC", BaseID: mon.BipID, QuoteID: ltc.BipID},
		{Base: "BTC", Quote: "LTC", BaseID: btc.BipID, QuoteID: ltc.BipID, LotSize: 5},
	}
	if got := tradingMarkets(x, held); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
}

// TestTradingCoinDecimals: the page draws amounts and rates with 8 decimals,
// so each coin traded must have them.
func TestTradingCoinDecimals(t *testing.T) {
	for _, id := range append([]uint32{mon.BipID}, nativeWallets...) {
		ui, err := asset.UnitInfo(id)
		if err != nil || ui.Conventional.ConversionFactor != 1e8 {
			t.Errorf("%s: %d atoms a coin (%v), want 1e8", coinSymbol(id), ui.Conventional.ConversionFactor, err)
		}
	}
}

type fakeFeed struct {
	c      chan *core.BookUpdate
	closed bool
}

func (f *fakeFeed) Next() <-chan *core.BookUpdate { return f.c }
func (f *fakeFeed) Close()                        { f.closed = true }
func (f *fakeFeed) Candles(string) error          { return nil }

// TestTradingBook: the 9 lowest of 12 asks and all 3 bids, best first, from
// core's own book; its changes are reported until Close, or until core closes
// the feed, after which the book is not read.
func TestTradingBook(t *testing.T) {
	snap := &msgjson.OrderBook{MarketID: "m"}
	add := func(side uint8, rate, qty uint64) {
		var id order.OrderID
		id[0] = byte(len(snap.Orders) + 1)
		snap.Orders = append(snap.Orders, &msgjson.BookOrderNote{
			OrderNote: msgjson.OrderNote{OrderID: id[:]},
			TradeNote: msgjson.TradeNote{Side: side, Rate: rate, Quantity: qty},
		})
	}
	var wantAsks []BookOrder
	for i := range uint64(12) {
		rate := 100 + (i*5)%12 // out of order
		add(msgjson.SellOrderNum, rate, rate*10)
	}
	for rate := range uint64(9) {
		wantAsks = append(wantAsks, BookOrder{100 + rate, (100 + rate) * 10})
	}
	for _, rate := range []uint64{97, 99, 98} {
		add(msgjson.BuyOrderNum, rate, rate)
	}
	ob := orderbook.NewOrderBook(dex.NewLogger("T", slog.LevelOff, nil))
	if err := ob.Sync(snap); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{}, 2)
	open := func() (*tradingBook, *fakeFeed, chan struct{}) {
		feed := &fakeFeed{c: make(chan *core.BookUpdate, 4)}
		changed := make(chan struct{}, 8)
		b := &tradingBook{ob: ob, feed: feed, done: make(chan struct{})}
		go func() {
			b.run(func() { changed <- struct{}{} })
			ended <- struct{}{}
		}()
		return b, feed, changed
	}
	told := func(changed chan struct{}) {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(10 * time.Second):
			t.Fatal("a change, or the end, was not reported")
		}
	}

	b, feed, changed := open()
	asks, bids, err := b.Best(9)
	if want := []BookOrder{{99, 99}, {98, 98}, {97, 97}}; err != nil || !reflect.DeepEqual(asks, wantAsks) || !reflect.DeepEqual(bids, want) {
		t.Errorf("asks %v, bids %v, %v; want %v and %v", asks, bids, err, wantAsks, want)
	}
	feed.c <- &core.BookUpdate{}
	told(changed)
	close(feed.c)
	told(changed)
	if _, _, err := b.Best(9); !errors.Is(err, ErrTradingBookClosed) {
		t.Errorf("after core closed the feed: %v", err)
	}
	told(ended)

	b, feed, changed = open()
	b.Close()
	b.Close()
	if !feed.closed {
		t.Error("core's feed left open")
	}
	told(ended)
	if len(changed) != 0 {
		t.Error("a change reported for Close")
	}

	b.ob = orderbook.NewOrderBook(dex.NewLogger("T", slog.LevelOff, nil))
	if _, _, err := b.Best(9); err == nil {
		t.Error("a book core has not filled yet: no error")
	}
}

// TestUSDValue: a coin's dollar rate until it is 2 hours old; none shown with
// "Show USD value" off, or on testnet.
func TestUSDValue(t *testing.T) {
	mgr, _, _ := newRateManager(t, utils.Mainnet)
	now := time.Now()
	if rate, show := mgr.usdRate("BTC", now); rate != 0 || !show {
		t.Errorf("before a refresh: %v %v, want none, shown", rate, show)
	}
	mgr.refreshRates(t.Context(), now)
	for _, c := range []struct {
		symbol string
		age    time.Duration
		want   float64
	}{{"BTC", 0, 60000}, {"BTC", 2 * time.Hour, 60000}, {"BTC", 2*time.Hour + time.Second, 0}, {"BTC", -3 * time.Hour, 0}, {"LTC", 0, 0}} {
		if rate, show := mgr.usdRate(c.symbol, now.Add(c.age)); rate != c.want || !show {
			t.Errorf("%s after %v: %v %v, want %v, shown", c.symbol, c.age, rate, show, c.want)
		}
	}
	if rate, show := mgr.TradingUSDRate("BTC"); rate != 60000 || !show {
		t.Errorf("BTC now: %v %v, want 60000, shown", rate, show)
	}
	mgr.SetShowUSDValue(false)
	if rate, show := mgr.usdRate("BTC", now); rate != 0 || show {
		t.Errorf("turned off: %v %v", rate, show)
	}
	mgr.SetShowUSDValue(true)
	mgr.params.NetType = utils.Testnet
	if rate, show := mgr.usdRate("BTC", now); rate != 0 || show {
		t.Errorf("testnet: %v %v", rate, show)
	}
	if got := values.NewMarket("BTC", "USDT"); got != values.BTCUSDTMarket {
		t.Errorf("BTC's market is %s", got)
	}
}
