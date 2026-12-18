package trading

import (
	"errors"
	"image"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/device"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/notification"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// fakeMarkets is libwallet to the Markets page: two markets, each with its
// order book.
type fakeMarkets struct {
	mu      sync.Mutex
	markets []libwallet.TradingMarket
	err     error
	openErr error
	opening func() // run at each open, if set
	rating  func() // run at each read of a USD rate, if set
	stopped bool   // trading not running
	show    bool
	books   []*fakeBook // opened, in order
}

type fakeBook struct {
	f          *fakeMarkets
	baseID     uint32
	quoteID    uint32
	changed    func()
	asks, bids []libwallet.BookOrder
	err        error
	closes     int
	asked      int // the orders a side Best was last asked for
}

func (f *fakeMarkets) TradingRunning() bool { return !f.stopped }

func (f *fakeMarkets) TradingMarkets() ([]libwallet.TradingMarket, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.markets, false, f.err
}

func (f *fakeMarkets) OpenTradingBook(baseID, quoteID uint32, changed func()) (libwallet.TradingBook, error) {
	if f.opening != nil {
		f.opening()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return nil, f.openErr
	}
	b := &fakeBook{f: f, baseID: baseID, quoteID: quoteID, changed: changed, asks: []libwallet.BookOrder{{Rate: uint64(quoteID), Qty: 1}}, bids: []libwallet.BookOrder{{Rate: uint64(quoteID) - 1, Qty: 1}}}
	f.books = append(f.books, b)
	return b, nil
}

func (f *fakeMarkets) TradingUSDRate(symbol string) (float64, bool) {
	if f.rating != nil {
		f.rating()
	}
	return map[string]float64{"BTC": 60_000, "LTC": 80}[symbol], f.show
}

func (b *fakeBook) Best(n int) ([]libwallet.BookOrder, []libwallet.BookOrder, error) {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	b.asked = n
	return b.asks, b.bids, b.err
}

func (b *fakeBook) Close() {
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	b.closes++
}

func (f *fakeMarkets) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.books)
}

// shownOrders are the rates of the best ask and the best bid shown, 0 with
// none.
func shownOrders(pg *MarketsPage) (rates [2]uint64) {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	for i, side := range [][]libwallet.BookOrder{pg.asks, pg.bids} {
		if len(side) > 0 {
			rates[i] = side[0].Rate
		}
	}
	return rates
}

// refreshed is refresh with the book's part waited for.
func refreshed(pg *MarketsPage) {
	pg.readMarkets()
	pg.syncBook()
}

func marketsPage(t *testing.T, f *fakeMarkets) *MarketsPage {
	t.Helper()
	th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
	l := &load.Load{AppInfo: &load.AppInfo{}, Theme: th, Toast: notification.NewToast(th), Device: &device.Device{}}
	return newMarketsPage(l, f)
}

func twoMarkets() []libwallet.TradingMarket {
	return []libwallet.TradingMarket{
		{Base: "VAR", Quote: "BTC", BaseID: 1, QuoteID: 20, Spot: &libwallet.TradingSpot{Rate: 2000, Stamp: time.Now()}},
		{Base: "VAR", Quote: "LTC", BaseID: 1, QuoteID: 30, Spot: &libwallet.TradingSpot{Rate: 1e8, Stamp: time.Now()}},
	}
}

// TestSpotStats: the change is the move from the rate 24 hours ago, not the
// high less the low, the percent a hundred times core's fraction, and the
// volume in the quote coin as given, not one divided by the rate. A market
// with no trades has a dash for each figure.
func TestSpotStats(t *testing.T) {
	texts := func(m *libwallet.TradingMarket, usd string) []string {
		var got []string
		for _, s := range spotStats(m, usd) {
			got = append(got, s.value, s.under)
		}
		return got
	}
	m := &libwallet.TradingMarket{Base: "VAR", Quote: "BTC", Spot: &libwallet.TradingSpot{
		Rate: 2100, Change24: 0.05, High24: 2200, Low24: 1900, Vol24: 1000e8, QuoteVol24: 2_100_000,
		Stamp: time.Now(),
	}}
	want := []string{
		"0.00002100 BTC", "≈ $1.26", "+0.00000100 BTC", "+5.00%", "0.00002200 BTC", "", "0.00001900 BTC", "",
		"1000 VAR", "", "0.021 BTC", "",
	}
	if got := texts(m, "≈ $1.26"); !slices.Equal(got, want) {
		t.Errorf("up 5%%: %q, want %q", got, want)
	}
	m.Spot.Change24 = -0.2
	if got := texts(m, "")[2:4]; !slices.Equal(got, []string{"−0.00000525 BTC", "−20.00%"}) {
		t.Errorf("down 20%%: %q", got)
	}
	m.Spot.Change24, m.Spot.Stamp = 1.7, time.Now().Add(-59*time.Minute) // from 777.8, so 778
	if got := texts(m, "")[2:4]; !slices.Equal(got, []string{"+0.00001322 BTC", "+170.00%"}) {
		t.Errorf("up 170%%, sent 59 minutes ago: %q", got)
	}
	for _, c := range []struct {
		rate   uint64
		change float64
		want   int64
		ok     bool
	}{
		{1 << 63, 3, 0, false},    // the rate past an int64
		{1 << 61, -0.9, 0, false}, // the rate then past one
		{2100, -0.6, 2100 - 5250, true},
		{20_000, 9_999, 19_998, true},
		{20_000, 10_000, 0, false},
	} {
		if got, ok := priceChange(c.rate, c.change); got != c.want || ok != c.ok {
			t.Errorf("a change of %v to %d: %d %v, want %d %v", c.change, c.rate, got, ok, c.want, c.ok)
		}
	}
	values.UserLanguages = []string{localizable.UKRAINIAN}
	if got := texts(m, "")[:4]; !slices.Equal(got, []string{"0,00002100 BTC", "", "+0,00001322 BTC", "+170,00%"}) {
		t.Errorf("in Ukrainian: %q", got)
	}
	values.UserLanguages = []string{values.DefaultLanguage}
	for _, c := range [][2]uint64{{2200, 0}, {0, 1900}} {
		m.Spot.High24, m.Spot.Low24 = c[0], c[1]
		if got := texts(m, "")[4:8]; !slices.Equal(got, []string{"—", "", "—", ""}) {
			t.Errorf("high %d, low %d: %q, want dashes", c[0], c[1], got)
		}
	}
	m.Spot.Change24, m.Spot.High24, m.Spot.Low24, m.Spot.Vol24, m.Spot.QuoteVol24 = 0, 0, 0, 0, 0
	if got, want := texts(m, ""), []string{"0.00002100 BTC", "", "+0.00000000 BTC", "+0.00%", "—", "", "—", "", "0 VAR", "", "0 BTC", ""}; !slices.Equal(got, want) {
		t.Errorf("no trades in 24 hours: %q, want %q", got, want)
	}
	for _, change := range []float64{-1, -1e30, 1e30} {
		m.Spot.Change24 = change
		if got := texts(m, "")[2:4]; !slices.Equal(got, []string{"—", ""}) {
			t.Errorf("a change of %v, which no price makes: %q", change, got)
		}
	}
	m.Spot.Change24, m.Spot.Vol24, m.Spot.Stamp = 0, 1, time.Now().Add(-time.Hour)
	if got, want := texts(m, "≈ $—"), []string{"0.00002100 BTC", "≈ $—", "—", "", "—", "", "—", "", "—", "", "—", ""}; !slices.Equal(got, want) {
		t.Errorf("figures no longer sent: %q, want the price and dashes %q", got, want)
	}
	m.Spot = nil
	if got, want := texts(m, "≈ $—"), []string{"—", "≈ $—", "—", "", "—", "", "—", "", "—", "", "—", ""}; !slices.Equal(got, want) {
		t.Errorf("no trades: %q, want %q", got, want)
	}
}

// TestUSDLine: the price in the quote coin times that coin's dollar rate.
func TestUSDLine(t *testing.T) {
	for _, c := range []struct {
		price uint64
		rate  float64
		show  bool
		want  string
	}{
		{2000, 60_000, true, "≈ $1.20"},
		{17, 60_000, true, "≈ $0.01"},
		{16, 60_000, true, "≈ $0.0096"},
		{5, 60_000, true, "≈ $0.0030"},
		{1, 80, true, "≈ $0.00000080"},
		{2000, 0, true, "≈ $—"},
		{0, 60_000, true, "≈ $—"},
		{2000, 60_000, false, ""},
	} {
		if got := usdLine(c.price, c.rate, c.show); got != c.want {
			t.Errorf("%d at $%v, shown %v: %q, want %q", c.price, c.rate, c.show, got, c.want)
		}
	}
}

// TestBookRows: 9 asks, the lowest last, next to the bids; 3 bids best first,
// then 6 empty rows.
func TestBookRows(t *testing.T) {
	orders := func(rates ...uint64) []libwallet.BookOrder {
		rows := make([]libwallet.BookOrder, 9)
		for i, r := range rates {
			if r > 0 {
				rows[i] = libwallet.BookOrder{Rate: r, Qty: 5}
			}
		}
		return rows
	}
	if got, want := bookRows(orders(1, 2, 3, 4, 5, 6, 7, 8, 9), true), orders(9, 8, 7, 6, 5, 4, 3, 2, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("asks %v, want %v", got, want)
	}
	if got, want := bookRows(orders(3, 2, 1)[:3], false), orders(3, 2, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("3 bids %v, want %v", got, want)
	}
	if got, want := bookRows(orders(1, 2)[:2], true), orders(0, 0, 0, 0, 0, 0, 0, 2, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("2 asks %v, want %v", got, want)
	}
}

// TestMarketsPageBook: the book open is the one of the market shown, and
// follows its changes; a pick, the page's end, or a feed core closed closes
// it, and the next read opens the one needed.
func TestMarketsPageBook(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets(), show: true}
	pg := marketsPage(t, f)
	usd := func() string {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return pg.usd
	}
	none := [2]uint64{}
	pg.shown = true
	refreshed(pg)
	refreshed(pg)
	if len(f.books) != 1 || f.books[0].baseID != 1 || f.books[0].quoteID != 20 {
		t.Fatalf("opened %+v, want VAR/BTC's once", f.books)
	}
	if n := f.books[0].asked; n != 9 {
		t.Errorf("%d orders a side asked for, want 9", n)
	}
	if usd, got := usd(), shownOrders(pg); usd != "≈ $1.20" || got != [2]uint64{20, 19} {
		t.Errorf("VAR/BTC: %q, best ask and bid %v", usd, got)
	}
	f.books[0].asks = []libwallet.BookOrder{{Rate: 21, Qty: 1}}
	f.books[0].changed()
	if got := shownOrders(pg); got != [2]uint64{21, 19} {
		t.Errorf("after a change: best ask and bid %v, want 21 and 19", got)
	}

	f.rating = func() { f.rating = nil; pg.pick("VAR/LTC") } // during a read
	pg.readMarkets()
	if usd, got := usd(), shownOrders(pg); usd != "" || got != none {
		t.Errorf("just picked: VAR/BTC's %q and orders %v stay", usd, got)
	}
	if len(pg.wake) != 1 {
		t.Error("just picked: no read asked for")
	}
	f.books[0].changed() // VAR/BTC's book, not closed yet
	if got := shownOrders(pg); got != none {
		t.Errorf("just picked: VAR/BTC's orders %v under VAR/LTC", got)
	}
	refreshed(pg)
	if len(f.books) != 2 || f.books[1].quoteID != 30 || f.books[0].closes != 1 {
		t.Fatalf("after the pick: %d books, the first closed %d times", len(f.books), f.books[0].closes)
	}
	if usd, got := usd(), shownOrders(pg); usd != "≈ $80.00" || got != [2]uint64{30, 29} {
		t.Errorf("VAR/LTC: %q, best ask and bid %v", usd, got)
	}

	f.books[1].err = libwallet.ErrTradingBookClosed
	f.books[1].changed()
	if got := shownOrders(pg); got != none {
		t.Errorf("a closed book's orders stay: %v", got)
	}
	refreshed(pg)
	if len(f.books) != 3 || f.books[2].quoteID != 30 {
		t.Fatalf("a closed book: %d opened, want it opened again", len(f.books))
	}

	// The server no longer sends the figures: the USD line is of no old price.
	f.markets[1].Spot.Stamp = time.Now().Add(-spotMax)
	refreshed(pg)
	if usd := usd(); usd != "≈ $—" {
		t.Errorf("an old price: %q", usd)
	}

	// The server out of reach: the markets last read stay, under its line.
	f.err, f.markets = libwallet.ErrTradingNoServer, nil
	refreshed(pg)
	if pg.current() == nil || pg.failure() != values.StrCannotReachServer {
		t.Errorf("server out of reach: market %v, line %q", pg.current(), pg.failure())
	}
	if got := shownOrders(pg); got != none {
		t.Errorf("server out of reach: the old orders %v show", got)
	}
	// Back, the orders wait for core's new book.
	f.err, f.markets = nil, twoMarkets()
	refreshed(pg)
	if got := shownOrders(pg); got != none {
		t.Errorf("server back, no new book yet: the old orders %v show", got)
	}
	f.books[2].changed()
	if got := shownOrders(pg); got != [2]uint64{30, 29} {
		t.Errorf("server back: orders %v, want the new book's", got)
	}

	pg.OnNavigatedFrom()
	waitFor(t, "the page's end left the book open", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.books[2].closes == 1
	})
	refreshed(pg) // a read under way at the page's end
	if len(f.books) != 3 {
		t.Error("a read after the page's end opened a book")
	}

	pg.shown = true
	refreshed(pg)
	f.err = libwallet.ErrTradingNotRunning // as it stops during a read
	refreshed(pg)
	if pg.running || len(f.books) != 4 || f.books[3].closes != 1 {
		t.Errorf("trading stopped: running %v, %d books, the last closed %d times", pg.running, len(f.books), f.books[3].closes)
	}
	f.err, f.stopped = nil, true
	refreshed(pg)
	if pg.running || len(f.books) != 4 {
		t.Errorf("trading still stopped: running %v, %d books", pg.running, len(f.books))
	}
}

// TestMarketsPageOpens: shown, the page reads the markets and opens the book
// by itself; left, it does neither, and does not hold the frame for an open
// under way; shown again, it starts over.
func TestMarketsPageOpens(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets()}
	entered, answer := make(chan struct{}, 1), make(chan struct{})
	f.opening = func() { entered <- struct{}{}; <-answer }
	pg := marketsPage(t, f)
	if !pg.running {
		t.Error("before the first read: trading not running")
	}
	pg.OnNavigatedTo()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("shown: no book asked for")
	}
	left := make(chan struct{})
	go func() { pg.OnNavigatedFrom(); close(left) }()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("left: the frame waits for the book")
	}
	if pg.cancel != nil {
		t.Error("left: read loop kept")
	}
	close(answer)
	waitFor(t, "left during the open: the book stays open", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.books) == 1 && f.books[0].closes == 1
	})
	pg.OnNavigatedTo()
	waitFor(t, "shown again: no book opened", func() bool { return f.opened() == 2 })
	pg.OnNavigatedFrom()
}

// TestMarketsPageRedraws: what a read of the markets or a change of the book
// brings is drawn at once.
func TestMarketsPageRedraws(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets()}
	pg, win := marketsPage(t, f), &fakeWindow{}
	pg.OnAttachedToNavigator(win)
	pg.shown = true
	refreshed(pg)
	for name, change := range map[string]func(){"markets read": pg.readMarkets, "book changed": f.books[0].changed} {
		n := win.count()
		if change(); win.count() != n+1 {
			t.Errorf("%s: %d redraws, want 1", name, win.count()-n)
		}
	}
}

// TestMarketsPageOneRead: a read waits for the one before it, as of a page
// left and shown again, so an older answer never lands last.
func TestMarketsPageOneRead(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets()}
	entered, answer := make(chan struct{}, 2), make(chan struct{})
	f.rating = func() { entered <- struct{}{}; <-answer }
	pg := marketsPage(t, f)
	var reads sync.WaitGroup
	reads.Go(pg.readMarkets)
	<-entered
	reads.Go(pg.readMarkets)
	select {
	case <-entered:
		t.Fatal("two reads at a time")
	case <-time.After(200 * time.Millisecond):
	}
	close(answer)
	reads.Wait()
}

// TestMarketsPageMarketsGone: markets the server no longer lists go, with
// their orders, and their book closes. Those last known show on a page opened
// with the server out of reach.
func TestMarketsPageMarketsGone(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets()}
	pg := marketsPage(t, f)
	pg.shown = true
	refreshed(pg)
	f.markets, f.openErr = twoMarkets()[1:], errors.New("no")
	refreshed(pg)
	if got := shownOrders(pg); got != [2]uint64{} {
		t.Errorf("VAR/BTC gone: its orders %v under VAR/LTC", got)
	}
	f.openErr = nil
	pg.bookTried = time.Time{}
	refreshed(pg)
	if len(f.books) != 2 {
		t.Fatalf("VAR/LTC shown: %d books opened, want 2", len(f.books))
	}
	f.markets = nil
	refreshed(pg)
	if pg.current() != nil || f.books[0].closes != 1 || f.books[1].closes != 1 {
		t.Errorf("market %v stays, the books closed %d and %d times", pg.current(), f.books[0].closes, f.books[1].closes)
	}

	pg = marketsPage(t, &fakeMarkets{markets: twoMarkets(), err: libwallet.ErrTradingNoServer})
	pg.readMarkets()
	if pg.current() == nil {
		t.Error("opened with the server out of reach: the markets last known do not show")
	}
}

// TestMarketsPageSlowBook: while a book waits for the server, the markets are
// read on and no second one is asked for.
func TestMarketsPageSlowBook(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets()}
	entered, answer := make(chan struct{}, 2), make(chan struct{})
	f.opening = func() { entered <- struct{}{}; <-answer }
	pg := marketsPage(t, f)
	pg.shown = true
	read := make(chan struct{})
	go func() {
		pg.refresh()
		pg.refresh()
		close(read)
	}()
	<-entered
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Error("the reads wait for the book")
	}
	select {
	case <-entered:
		t.Error("a second open ran")
	case <-time.After(200 * time.Millisecond):
	}
	close(answer)
	<-read
	waitFor(t, "the book did not open", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return pg.book != nil
	})
	if len(entered) != 0 {
		t.Error("a second open ran")
	}
}

// TestMarketsPageBookRefused: a refused book is tried again after bookRetry,
// its error staying meanwhile, and at once for another market or the server
// back.
func TestMarketsPageBookRefused(t *testing.T) {
	f := &fakeMarkets{markets: twoMarkets(), openErr: errors.New("no")}
	pg := marketsPage(t, f)
	pg.shown = true
	refreshed(pg)
	var during error
	tries := 0
	f.opening = func() { during = pg.bookErr; tries++ }
	refreshed(pg)
	if pg.failure() != values.StrOrderBookNotAvailable || tries != 0 {
		t.Errorf("just refused: line %q, %d more tries", pg.failure(), tries)
	}
	pg.bookTried = time.Now().Add(-55 * time.Second)
	refreshed(pg)
	if tries != 0 {
		t.Error("55 seconds after a refusal: a try")
	}
	pg.bookTried = time.Now().Add(-time.Minute)
	refreshed(pg)
	if pg.bookErr == nil || during == nil || tries != 1 {
		t.Errorf("refused again: error %v, %v during the try, %d tries", pg.bookErr, during, tries)
	}
	pg.pick("VAR/LTC")
	if pg.bookErr != nil {
		t.Errorf("another market: %v stays", pg.bookErr)
	}
	refreshed(pg)
	if tries != 2 {
		t.Errorf("another market: %d tries, want one at once", tries)
	}
	f.opening = func() { tries++; pg.pick("VAR/BTC") }
	pg.bookTried = time.Time{}
	refreshed(pg)
	if pg.bookErr != nil {
		t.Errorf("picked away during the try: %v under another market", pg.bookErr)
	}
	f.opening = func() { tries++ }
	pg.bookErr, pg.bookTried = f.openErr, time.Now()
	f.err = libwallet.ErrTradingNoServer
	refreshed(pg)
	if tries != 3 || pg.bookErr != nil {
		t.Errorf("server out of reach: %d tries, want 3; error %v, want none", tries, pg.bookErr)
	}
	pg.bookErr = f.openErr // of a try under way as the server went
	if got := pg.failure(); got != values.StrCannotReachServer {
		t.Errorf("server out of reach, a book refused: line %q", got)
	}
	pg.bookErr = nil
	f.err, f.openErr = nil, nil
	refreshed(pg)
	if pg.bookErr != nil || pg.book == nil {
		t.Errorf("server back: error %v, book %v", pg.bookErr, pg.book)
	}
	f.openErr = errors.New("no")
	pg.pick("VAR/LTC")
	refreshed(pg)
	f.openErr = nil
	pg.bookTried = time.Time{}
	refreshed(pg)
	if pg.bookErr != nil || pg.book == nil {
		t.Errorf("opened by the retry: error %v, book %v", pg.bookErr, pg.book)
	}
	pg.shown, pg.bookErr = false, errors.New("no")
	pg.syncBook()
	if pg.bookErr != nil {
		t.Error("the page gone: the refusal kept, so its return would wait")
	}
}

// TestMarketsPageDraws draws the page in each state it has.
func TestMarketsPageDraws(t *testing.T) {
	size := image.Pt(900, 1000)
	for name, f := range map[string]*fakeMarkets{
		"markets":          {markets: twoMarkets(), show: true},
		"no trades":        {markets: []libwallet.TradingMarket{{Base: "VAR", Quote: "BTC"}}},
		"server unreached": {err: libwallet.ErrTradingNoServer},
		"book refused":     {markets: twoMarkets(), openErr: errors.New("no")},
	} {
		pg := marketsPage(t, f)
		pg.shown = true
		refreshed(pg)
		gtx := layout.Context{Ops: new(op.Ops), Source: new(input.Router).Source(), Constraints: layout.Exact(size)}
		pg.HandleUserInteractions(gtx)
		if d := pg.Layout(gtx); d.Size != size {
			t.Errorf("%s: drew %v", name, d.Size)
		}
		if pg.cancel == nil {
			t.Errorf("%s: drawn, but core is not read", name)
		}
		if name == "markets" {
			pg.pick("VAR/LTC")
			f.mu.Lock()
			f.markets = append([]libwallet.TradingMarket{{Base: "VAR", Quote: "X"}}, f.markets...)
			f.mu.Unlock()
			pg.readMarkets()
			pg.Layout(gtx)
			if got := pg.market.Selected(); got != "VAR/LTC" || pg.market.ItemsLen() != 3 {
				t.Errorf("a new market listed: the picker shows %s of %d", got, pg.market.ItemsLen())
			}
		}
		pg.OnNavigatedFrom()
	}
	if got, want := values.StringF(values.StrPriceIn, "BTC"), "Price (BTC)"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
