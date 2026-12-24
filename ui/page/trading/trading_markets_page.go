package trading

import (
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/text"
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// MarketsPageID is the Markets page's ID.
const MarketsPageID = "TradingMarkets"

const (
	bookDepth = 9 // orders shown of each side
	noFigure  = "—"

	spotMax   = time.Hour   // a market's figures older than this are not shown
	bookRetry = time.Minute // from a refused order book to the next try
)

// marketsBackend is what the page asks of libwallet; the AssetsManager.
type marketsBackend interface {
	TradingRunning() bool
	TradingMarkets() (markets []libwallet.TradingMarket, account bool, err error)
	OpenTradingBook(baseID, quoteID uint32, changed func()) (libwallet.TradingBook, error)
	TradingUSDRate(symbol string) (rate float64, show bool)
}

// MarketsPage is a market's last 24 hours and its order book (screens.md
// steps 4 and 5).
type MarketsPage struct {
	*app.GenericPageModal
	*load.Load
	readLoop
	be     marketsBackend
	chrome *chrome
	list   *widget.List
	market *cryptomaterial.DropDown
	names  []string // the dropdown's

	reads   sync.Mutex // one read at a time, so an older one never lands last
	opens   sync.Mutex // one opening or closing of an order book at a time
	mu      sync.Mutex
	shown   bool
	running bool
	markets []libwallet.TradingMarket
	err     error
	picked  string
	usd     string // the price's USD line
	// book is bookOf's order book; asks and bids its best orders.
	book       libwallet.TradingBook
	bookOf     string
	asks, bids []libwallet.BookOrder
	bookErr    error
	bookTried  time.Time // when bookErr came
}

// NewMarketsPage opens the Markets page.
func NewMarketsPage(l *load.Load) *MarketsPage { return newMarketsPage(l, l.AssetsManager) }

func newMarketsPage(l *load.Load, be marketsBackend) *MarketsPage {
	return &MarketsPage{
		GenericPageModal: app.NewGenericPageModal(MarketsPageID),
		Load:             l,
		readLoop:         newReadLoop(),
		be:               be,
		chrome:           newChrome(l),
		list:             &widget.List{List: layout.List{Axis: layout.Vertical}},
		market:           l.Theme.NewCommonDropDown(nil, nil, values.MarginPadding180, values.MarketDropdownGroup, false),
		running:          be.TradingRunning(),
	}
}

// OnNavigatedTo starts reading core while the page shows.
func (pg *MarketsPage) OnNavigatedTo() { pg.show() }

func (pg *MarketsPage) show() {
	pg.mu.Lock()
	pg.shown = true
	pg.mu.Unlock()
	pg.start(pg.refresh)
}

// OnNavigatedFrom stops the reads and closes the order book.
func (pg *MarketsPage) OnNavigatedFrom() {
	pg.stop()
	pg.mu.Lock()
	pg.shown = false
	pg.mu.Unlock()
	go pg.syncBook() // off the frame: an open under way can wait for the server
}

// current is the market picked, or the first; pg.mu held.
func (pg *MarketsPage) current() *libwallet.TradingMarket {
	for i := range pg.markets {
		if pg.markets[i].Name() == pg.picked {
			return &pg.markets[i]
		}
	}
	if len(pg.markets) > 0 {
		return &pg.markets[0]
	}
	return nil
}

// refresh reads the markets, then has the order book of the one shown opened:
// off the reads, as the open waits for the server, up to a minute.
func (pg *MarketsPage) refresh() {
	pg.readMarkets()
	go pg.syncBook()
}

func (pg *MarketsPage) readMarkets() {
	pg.reads.Lock()
	running := pg.be.TradingRunning()
	var markets []libwallet.TradingMarket
	var err error
	if running {
		markets, _, err = pg.be.TradingMarkets()
		running = !errors.Is(err, libwallet.ErrTradingNotRunning)
	}
	pg.mu.Lock()
	pg.running, pg.err = running, err
	if errors.Is(err, libwallet.ErrTradingNoServer) {
		// The orders can be long gone; the server back, core's first book
		// change brings the new ones.
		pg.asks, pg.bids, pg.bookErr = nil, nil, nil
	}
	if err == nil || len(markets) > 0 {
		pg.markets = markets
	}
	m := pg.current()
	pg.mu.Unlock()
	if m != nil {
		var price uint64
		if recent(m.Spot) {
			price = m.Spot.Rate
		}
		rate, show := pg.be.TradingUSDRate(m.Quote)
		pg.mu.Lock()
		if pg.current().Name() == m.Name() { // not picked away meanwhile
			pg.usd = usdLine(price, rate, show)
		}
		pg.mu.Unlock()
	}
	pg.reads.Unlock()
	pg.reload()
}

func (pg *MarketsPage) reload() {
	if w := pg.ParentWindow(); w != nil {
		w.Reload()
	}
}

// syncBook opens the order book of the market shown and closes the one
// before; with the page gone or trading not running it only closes. A book
// the server refused waits bookRetry for the next try, as a try can hold back
// the server's other messages in core.
func (pg *MarketsPage) syncBook() {
	pg.opens.Lock()
	defer pg.opens.Unlock()
	pg.mu.Lock()
	m := pg.current()
	if !pg.shown || !pg.running {
		m = nil
	}
	if m != nil && (pg.book != nil && pg.bookOf == m.Name() || pg.err != nil ||
		pg.bookErr != nil && time.Since(pg.bookTried) < bookRetry) {
		pg.mu.Unlock()
		return
	}
	old := pg.book
	pg.book, pg.bookOf, pg.asks, pg.bids = nil, "", nil, nil
	if m == nil {
		pg.bookErr = nil
	}
	pg.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if m == nil {
		return
	}
	book, err := pg.be.OpenTradingBook(m.BaseID, m.QuoteID, pg.readBook)
	pg.mu.Lock()
	switch {
	case err == nil:
		pg.book, pg.bookOf, pg.bookErr = book, m.Name(), nil
	case pg.current() != nil && pg.current().Name() == m.Name(): // not picked away meanwhile
		pg.bookErr, pg.bookTried = err, time.Now()
	}
	pg.mu.Unlock()
	pg.readBook()
}

// readBook reads the best orders of the open book, unless another market was
// picked since it opened. One core closed is dropped: the next refresh opens
// it again.
func (pg *MarketsPage) readBook() {
	pg.mu.Lock()
	book := pg.book
	if m := pg.current(); book != nil && m != nil && m.Name() == pg.bookOf {
		asks, bids, err := book.Best(bookDepth)
		if err != nil {
			pg.book, pg.bookOf, asks, bids = nil, "", nil, nil
		}
		pg.asks, pg.bids = asks, bids
	}
	pg.mu.Unlock()
	pg.reload()
}

// listMarkets gives the dropdown the markets last read; pg.mu held.
func (pg *MarketsPage) listMarkets() {
	names := make([]string, len(pg.markets))
	items := make([]cryptomaterial.DropDownItem, len(pg.markets))
	for i := range pg.markets {
		names[i] = pg.markets[i].Name()
		items[i] = cryptomaterial.DropDownItem{Text: names[i]}
	}
	if !slices.Equal(names, pg.names) {
		pg.names = names
		pg.market.SetItems(items)
		pg.market.SetSelectedValue(pg.picked)
	}
}

// HandleUserInteractions runs the page's clicks.
func (pg *MarketsPage) HandleUserInteractions(gtx C) {
	if pg.market.Changed(gtx) {
		pg.pick(pg.market.Selected())
	}
}

// pick shows another market.
func (pg *MarketsPage) pick(name string) {
	pg.mu.Lock()
	pg.picked, pg.usd = name, ""
	pg.asks, pg.bids, pg.bookErr = nil, nil, nil
	pg.mu.Unlock()
	pg.refreshSoon()
}

// Layout draws the page.
func (pg *MarketsPage) Layout(gtx C) D {
	// Home passes a page over this one on to its OnNavigatedFrom, not its
	// return.
	if pg.cancel == nil {
		pg.show()
	}
	pg.mu.Lock()
	pg.listMarkets()
	running, failed, usd, asks, bids := pg.running, pg.failure(), pg.usd, pg.asks, pg.bids
	var m *libwallet.TradingMarket
	if cur := pg.current(); cur != nil {
		c := *cur
		m = &c
	}
	pg.mu.Unlock()
	return layout.UniformInset(values.MarginPadding24).Layout(gtx, func(gtx C) D {
		return pg.chrome.layout(gtx, pg.ParentWindow(), running, func(gtx C) D {
			var rows []layout.Widget
			if failed != "" {
				l := pg.Theme.Body2(values.String(failed))
				l.Color = pg.Theme.Color.Danger
				rows = append(rows, l.Layout)
			}
			if m != nil {
				rows = append(rows, pg.statsCard(m, usd), pg.bookCard(m, asks, bids))
			}
			return pg.Theme.List(pg.list).Layout(gtx, len(rows), func(gtx C, i int) D {
				return layout.Inset{Bottom: values.MarginPadding10}.Layout(gtx, rows[i])
			})
		})
	})
}

// failure is the key of the line for a failed read, empty with none. Never the
// error's own text, as that can be the server's; pg.mu held.
func (pg *MarketsPage) failure() string {
	switch {
	case pg.err != nil:
		return values.StrCannotReachServer
	case pg.bookErr != nil:
		return values.StrOrderBookNotAvailable
	}
	return ""
}

func (pg *MarketsPage) card(gtx C, children ...layout.FlexChild) D {
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.WrapContent,
		Orientation: layout.Vertical,
		Background:  pg.Theme.Color.Surface,
		Padding:     layout.UniformInset(values.MarginPadding16),
		Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(14)},
	}.Layout(gtx, children...)
}

// stat is one figure of a market: its label, its value, and a small line
// under it.
type stat struct{ label, value, under string }

// recent: the server sends a market's figures each epoch, trades or none, so
// older ones are of a market suspended or a feed that failed.
func recent(s *libwallet.TradingSpot) bool { return s != nil && time.Since(s.Stamp) < spotMax }

// spotStats are a market's price and last 24 hours; a figure with no trades
// behind it, or not recent, is a dash.
func spotStats(m *libwallet.TradingMarket, usd string) []stat {
	price, change, percent, high, low, vol, quoteVol := noFigure, noFigure, "", noFigure, noFigure, noFigure, noFigure
	if s := m.Spot; s != nil {
		price = rateText(s.Rate) + " " + m.Quote
	}
	if s := m.Spot; recent(s) {
		if d, ok := priceChange(s.Rate, s.Change24); ok {
			change, percent = signed(d < 0, rateText(uint64(max(d, -d)))+" "+m.Quote), percentText(s.Change24)
		}
		if s.High24 > 0 && s.Low24 > 0 {
			high, low = rateText(s.High24)+" "+m.Quote, rateText(s.Low24)+" "+m.Quote
		}
		vol, quoteVol = coinAmount(s.Vol24, m.Base), coinAmount(s.QuoteVol24, m.Quote)
	}
	return []stat{
		{values.String(values.StrPrice), price, usd},
		{values.String(values.StrChange24h), change, percent},
		{values.String(values.StrHigh24h), high, ""},
		{values.String(values.StrLow24h), low, ""},
		{values.String(values.StrVolume24h), vol, ""},
		{values.String(values.StrVolume24h), quoteVol, ""},
	}
}

// priceChange is how far the rate moved in 24 hours, in atoms of the quote
// coin; change24 is the move as a fraction of the rate then.
func priceChange(rate uint64, change24 float64) (int64, bool) {
	then := math.Round(float64(rate) / (1 + change24))
	// A fall of 100% or more, or a rise past 1,000,000%, is no price's move.
	if !(change24 > -1 && change24 < 1e4 && then < 1<<62) || rate >= 1<<62 {
		return 0, false
	}
	return int64(rate) - int64(then), true
}

// percentText is a fraction in percent, with its sign and two decimals.
func percentText(fraction float64) string {
	return signed(fraction < 0, decimalSeparator(fmt.Sprintf("%.2f", math.Abs(100*fraction)))+"%")
}

func signed(negative bool, s string) string {
	if negative {
		return "−" + s
	}
	return "+" + s
}

// rateText is a rate with all its 8 decimals, so that prices line up.
func rateText(rate uint64) string {
	return decimalSeparator(fmt.Sprintf("%d.%08d", rate/1e8, rate%1e8))
}

func decimalSeparator(s string) string {
	if values.UserLanguages[0] == localizable.UKRAINIAN {
		return strings.Replace(s, ".", ",", 1)
	}
	return s
}

// usdLine is a price's USD value at usdRate dollars a quote coin: empty when
// it is not shown, a dash with no price or no rate. Under a cent it has two
// significant digits.
func usdLine(price uint64, usdRate float64, show bool) string {
	if !show {
		return ""
	}
	if price == 0 || usdRate <= 0 {
		return "≈ $" + noFigure
	}
	usd, decimals := float64(price)/1e8*usdRate, 2
	if usd < 0.01 {
		decimals = 1 - int(math.Floor(math.Log10(usd)))
	}
	return "≈ $" + decimalSeparator(fmt.Sprintf("%.*f", decimals, usd))
}

func (pg *MarketsPage) statsCard(m *libwallet.TradingMarket, usd string) layout.Widget {
	stats := spotStats(m, usd)
	const columns = 3
	return func(gtx C) D {
		return pg.card(gtx, layout.Rigid(func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					return layout.Inset{Right: values.MarginPadding24}.Layout(gtx, func(gtx C) D {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(pg.Theme.Body2(values.String(values.StrMarket)).Layout),
							layout.Rigid(pg.market.Layout),
						)
					})
				}),
				layout.Flexed(1, func(gtx C) D {
					var rows []layout.FlexChild
					for row := range slices.Chunk(stats, columns) {
						rows = append(rows, layout.Rigid(func(gtx C) D {
							var cells []layout.FlexChild
							for _, s := range row {
								cells = append(cells, layout.Flexed(1, func(gtx C) D { return pg.layoutStat(gtx, s) }))
							}
							return layout.Inset{Bottom: values.MarginPadding16}.Layout(gtx, func(gtx C) D {
								return layout.Flex{}.Layout(gtx, cells...)
							})
						}))
					}
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
				}),
			)
		}))
	}
}

func (pg *MarketsPage) layoutStat(gtx C, s stat) D {
	value := pg.Theme.Body1(s.value)
	value.Font.Weight = font.SemiBold
	caption := func(text string) layout.FlexChild {
		l := pg.Theme.Caption(text)
		l.Color = pg.Theme.Color.GrayText2
		return layout.Rigid(l.Layout)
	}
	rows := []layout.FlexChild{caption(s.label), layout.Rigid(value.Layout)}
	if s.under != "" {
		rows = append(rows, caption(s.under))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

// bookRows are the rows of one side, bookDepth of them, empty past its
// orders: the bids best first, the asks best last, next to the bids.
func bookRows(best []libwallet.BookOrder, asks bool) []libwallet.BookOrder {
	rows := make([]libwallet.BookOrder, bookDepth)
	copy(rows, best)
	if asks {
		slices.Reverse(rows)
	}
	return rows
}

func (pg *MarketsPage) bookCard(m *libwallet.TradingMarket, asks, bids []libwallet.BookOrder) layout.Widget {
	title := pg.Theme.H6(values.String(values.StrOrderBook))
	title.Font.Weight = font.SemiBold
	row := func(price, qty cryptomaterial.Label) layout.FlexChild {
		qty.Alignment = text.End
		return layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: values.MarginPadding2, Bottom: values.MarginPadding2}.Layout(gtx, func(gtx C) D {
				return layout.Flex{}.Layout(gtx, layout.Flexed(1, price.Layout), layout.Flexed(1, qty.Layout))
			})
		})
	}
	rows := []layout.FlexChild{
		layout.Rigid(title.Layout),
		row(pg.Theme.Body2(values.StringF(values.StrPriceIn, m.Quote)), pg.Theme.Body2(values.StringF(values.StrQuantityIn, m.Base))),
	}
	side := func(key string, orders []libwallet.BookOrder, c color.NRGBA) {
		head := pg.Theme.Caption(values.String(key))
		head.Color = pg.Theme.Color.GrayText2
		head.Font.Weight = font.SemiBold
		rows = append(rows, layout.Rigid(head.Layout))
		for _, o := range orders {
			price, qty := pg.Theme.Body2(""), pg.Theme.Body2("")
			if o.Qty > 0 {
				price, qty = pg.Theme.Body2(rateText(o.Rate)), pg.Theme.Body2(strings.TrimSuffix(coinAmount(o.Qty, ""), " "))
				price.Color = c
				price.Font.Weight = font.SemiBold
			}
			rows = append(rows, row(price, qty))
		}
	}
	side(values.StrAsks, bookRows(asks, true), pg.Theme.Color.Danger)
	rows = append(rows, layout.Rigid(pg.Theme.Separator().Layout))
	side(values.StrBids, bookRows(bids, false), pg.Theme.Color.Success)
	return func(gtx C) D { return pg.card(gtx, rows...) }
}
