package trading

import (
	"context"
	"errors"
	"image"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"gioui.org/font"
	"gioui.org/io/clipboard"
	"gioui.org/layout"
	"gioui.org/text"
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/page/components"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// CoinPageID is a BTC or LTC wallet page's ID, with its symbol after: a
// page displayed replaces only another of the same coin.
const CoinPageID = "TradingCoin"

// CoinTabs are a coin page's tabs, in the sidebar's order.
var CoinTabs = []string{values.StrInfo, values.StrSend, values.StrReceive, values.StrTransactions}

const (
	recentTxs   = 5  // on Info
	txsPerPage  = 20 // on Transactions
	refreshTick = 5 * time.Second
)

// coinBackend is what the page asks of libwallet; the AssetsManager.
type coinBackend interface {
	TradingRunning() bool
	TradingCoinWallet(symbol string) (*libwallet.CoinWallet, error)
	TradingCoinTxs(symbol string, n int, before string) ([]libwallet.CoinTx, error)
	TradingCoinNextAddress(symbol string) (string, error)
	TradingCoinSendFee(symbol, address string, atoms uint64, subtract bool) (uint64, bool, error)
	TradingCoinSend(symbol, address string, atoms uint64, subtract bool, startupPass string) (string, error)
	VerifyStartupPassphrase(pass string) error
}

// coinState is what the page last read from core, off the frame.
type coinState struct {
	running bool
	wallet  *libwallet.CoinWallet
	err     error // the last read's
	txs     []libwallet.CoinTx
	// more: Transactions has a next page.
	more bool
	// before: the page of Transactions read, as pages holds it.
	before string
}

// CoinPage is a BTC or LTC wallet of core's: Info, Send, Receive and
// Transactions (screens.md step 3).
type CoinPage struct {
	*app.GenericPageModal
	*load.Load
	be     coinBackend
	tick   time.Duration // how often a shown page reads core again
	symbol string
	chrome *chrome
	list   *widget.List

	mu    sync.Mutex
	tab   string
	state coinState
	// pages holds, per Transactions page shown, the ID its list starts
	// after: "" for the first.
	pages []string
	qr    image.Image
	qrFor string
	// Send's state, set by its goroutines.
	fee     string // the estimate's line
	feeSeq  int    // the last estimate asked for
	sendErr string
	sending bool
	// The fields' errors and the form's clearing, set off the frame and
	// applied on it: an editor is the frame's alone.
	addrErr, amountErr, startupErr string
	clearForm, clearStartup        bool

	cancel context.CancelFunc
	wake   chan struct{}

	viewAll, copyAddr, nextAddr, prevPage, nextPage *cryptomaterial.Clickable
	address, amount, startup                        cryptomaterial.Editor
	max, send                                       cryptomaterial.Button
	subtract                                        widget.Bool
	lastInput                                       string // address, amount and subtract the fee is for
	lastStartup                                     string
}

// NewCoinPage opens symbol's page on tab.
func NewCoinPage(l *load.Load, symbol, tab string) *CoinPage {
	return newCoinPage(l, l.AssetsManager, symbol, tab)
}

func newCoinPage(l *load.Load, be coinBackend, symbol, tab string) *CoinPage {
	pg := &CoinPage{
		GenericPageModal: app.NewGenericPageModal(CoinPageID + symbol),
		Load:             l,
		be:               be,
		tick:             refreshTick,
		symbol:           symbol,
		chrome:           newChrome(l),
		list:             &widget.List{List: layout.List{Axis: layout.Vertical}},
		tab:              values.StrInfo,
		state:            coinState{running: be.TradingRunning()},
		pages:            []string{""},
		viewAll:          l.Theme.NewClickable(true),
		copyAddr:         l.Theme.NewClickable(true),
		nextAddr:         l.Theme.NewClickable(true),
		prevPage:         l.Theme.NewClickable(true),
		nextPage:         l.Theme.NewClickable(true),
		address:          l.Theme.Editor(new(widget.Editor), values.String(values.StrDestAddr)),
		amount:           l.Theme.Editor(new(widget.Editor), values.String(values.StrAmount)),
		startup:          l.Theme.EditorPassword(new(widget.Editor), values.String(values.StrStartupPassword)),
		max:              l.Theme.OutlineButton(values.String(values.StrMax)),
		send:             l.Theme.Button(values.String(values.StrSend)),
		wake:             make(chan struct{}, 1),
	}
	pg.address.Editor.SingleLine, pg.amount.Editor.SingleLine, pg.startup.Editor.SingleLine = true, true, true
	pg.SelectTab(tab)
	return pg
}

// Symbol is the page's coin.
func (pg *CoinPage) Symbol() string { return pg.symbol }

// SelectedTab is the tab shown.
func (pg *CoinPage) SelectedTab() string {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	return pg.tab
}

// SelectTab shows tab, a CoinTabs value; Transactions opens on its first page.
func (pg *CoinPage) SelectTab(tab string) {
	pg.mu.Lock()
	pg.tab = tab
	pg.pages = []string{""}
	pg.mu.Unlock()
	pg.startup.Editor.SetText("") // only the Send tab keeps it
	pg.refreshSoon()
}

// OnNavigatedTo starts reading core every tick while the page shows.
func (pg *CoinPage) OnNavigatedTo() { pg.startReads() }

// startReads starts the read loop unless it runs. Layout calls it too: Home
// passes a page over it on to this one's OnNavigatedFrom, not its return.
func (pg *CoinPage) startReads() {
	if pg.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	pg.cancel = cancel
	go func(wake <-chan struct{}) {
		t := time.NewTicker(pg.tick)
		defer t.Stop()
		for {
			pg.refresh()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-wake:
			}
		}
	}(pg.wake)
}

// OnNavigatedFrom stops the reads and drops the startup password.
func (pg *CoinPage) OnNavigatedFrom() {
	pg.startup.Editor.SetText("")
	if pg.cancel != nil {
		pg.cancel()
		pg.cancel = nil
	}
}

// refreshSoon asks the read loop for a read now.
func (pg *CoinPage) refreshSoon() {
	select {
	case pg.wake <- struct{}{}:
	default: // one is due already
	}
}

// refresh reads the wallet and the transactions the tab shows.
func (pg *CoinPage) refresh() {
	pg.mu.Lock()
	tab, before := pg.tab, pg.pages[len(pg.pages)-1]
	pg.mu.Unlock()
	mgr := pg.be
	st := coinState{running: mgr.TradingRunning(), before: before}
	if st.running {
		st.wallet, st.err = mgr.TradingCoinWallet(pg.symbol)
		switch {
		case st.err != nil:
		case tab == values.StrInfo:
			st.txs, st.err = mgr.TradingCoinTxs(pg.symbol, recentTxs, "")
		case tab == values.StrTransactions:
			// One more than shown says whether a next page exists.
			st.txs, st.err = mgr.TradingCoinTxs(pg.symbol, txsPerPage+1, before)
			if st.more = len(st.txs) > txsPerPage; st.more {
				st.txs = st.txs[:txsPerPage]
			}
		}
		if errors.Is(st.err, libwallet.ErrTradingNotRunning) {
			st.running = false
		}
	}
	var qr image.Image
	if st.wallet != nil && st.wallet.Address != "" && st.wallet.Address != pg.qrAddress() {
		qr = pg.qrImage(st.wallet.Address)
	}
	pg.mu.Lock()
	pg.state = st
	if qr != nil {
		pg.qr, pg.qrFor = qr, st.wallet.Address
	}
	pg.mu.Unlock()
	pg.reload()
}

// reload redraws the window the page shows in.
func (pg *CoinPage) reload() {
	if w := pg.ParentWindow(); w != nil {
		w.Reload()
	}
}

func (pg *CoinPage) qrAddress() string {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	return pg.qrFor
}

// qrImage is addr's QR code with the coin's logo, as Receive shows a wallet's.
func (pg *CoinPage) qrImage(addr string) image.Image {
	logo := pg.Theme.Icons.CircleBTC
	if pg.symbol == "LTC" {
		logo = pg.Theme.Icons.CircleLTC
	}
	img, _ := components.AddressQR(addr, logo) // none drawn on an error
	return img
}

// HandleUserInteractions runs the page's clicks.
func (pg *CoinPage) HandleUserInteractions(gtx C) {
	if pg.viewAll.Clicked(gtx) {
		pg.SelectTab(values.StrTransactions)
	}
	prev, next := pg.prevPage.Clicked(gtx), pg.nextPage.Clicked(gtx)
	pg.mu.Lock()
	// A click before the last one's page is read waits for it.
	if shown := pg.state.before == pg.pages[len(pg.pages)-1]; shown {
		if prev && len(pg.pages) > 1 {
			pg.pages = pg.pages[:len(pg.pages)-1]
		} else if txs := pg.state.txs; next && pg.state.more && len(txs) > 0 {
			pg.pages = append(pg.pages, txs[len(txs)-1].ID)
		}
	}
	pg.mu.Unlock()
	if prev || next {
		pg.refreshSoon()
	}
	if pg.copyAddr.Clicked(gtx) {
		if addr := pg.qrAddress(); addr != "" {
			gtx.Execute(clipboard.WriteCmd{Data: io.NopCloser(strings.NewReader(addr))})
			pg.Toast.Notify(values.String(values.StrCopied))
		}
	}
	if pg.nextAddr.Clicked(gtx) {
		go func() {
			if _, err := pg.be.TradingCoinNextAddress(pg.symbol); err != nil {
				pg.Toast.NotifyError(errLine(err))
			}
			pg.refreshSoon()
		}()
	}
	pg.handleSend(gtx)
}

// handleSend runs the Send tab: Max, the fee estimate as the form changes, and
// the send.
func (pg *CoinPage) handleSend(gtx C) {
	pg.mu.Lock()
	w, sending := pg.state.wallet, pg.sending
	addrErr, amountErr, startupErr, clear, clearStartup := pg.addrErr, pg.amountErr, pg.startupErr, pg.clearForm, pg.clearStartup
	pg.addrErr, pg.amountErr, pg.startupErr, pg.clearForm, pg.clearStartup = "", "", "", false, false
	pg.mu.Unlock()
	pg.send.SetEnabled(!sending)
	if clear {
		pg.address.Editor.SetText("")
		pg.amount.Editor.SetText("")
	}
	if clear || clearStartup {
		pg.startup.Editor.SetText("")
	}
	if pg.max.Clicked(gtx) && w != nil {
		pg.amount.Editor.SetText(strings.TrimSuffix(coinAmount(w.Available, pg.symbol), " "+pg.symbol))
		pg.subtract.Value = true // the fee must come out of all of it
	}
	addr := strings.TrimSpace(pg.address.Editor.Text())
	input := addr + "|" + pg.amount.Editor.Text() + "|" + map[bool]string{true: "1"}[pg.subtract.Value]
	if input != pg.lastInput {
		pg.lastInput = input
		pg.amount.SetError("")
		pg.address.SetError("")
		addrErr, amountErr = "", "" // of the form before the change
		pg.estimateFee(addr)
	}
	if startup := pg.startup.Editor.Text(); startup != pg.lastStartup {
		pg.lastStartup = startup
		pg.startup.SetError("")
	}
	if addrErr != "" {
		pg.address.SetError(addrErr)
	}
	if amountErr != "" {
		pg.amount.SetError(amountErr)
	}
	if startupErr != "" {
		pg.startup.SetError(startupErr)
	}
	if !pg.send.Clicked(gtx) {
		return
	}
	atoms, err := parseCoinAmount(pg.amount.Editor.Text())
	if err != nil {
		pg.amount.SetError(values.String(values.StrInvalidAmount))
		return
	}
	if addr == "" {
		pg.address.SetError(values.String(values.StrInvalidAddress))
		return
	}
	startup := pg.startup.Editor.Text()
	subtract := pg.subtract.Value
	pg.mu.Lock()
	if pg.sending {
		pg.mu.Unlock()
		return
	}
	pg.sending, pg.sendErr = true, ""
	pg.mu.Unlock()
	go func() {
		txid, startupErr, err := sendCoins(pg.be, pg.symbol, addr, atoms, subtract, startup)
		pg.mu.Lock()
		pg.sending = false
		pg.startupErr = startupErr
		if !pg.setFieldErr(err) && err != nil {
			pg.sendErr = errLine(err)
		}
		pg.clearForm = txid != ""
		pg.clearStartup = true // each send asks for it again, as a VAR send does
		pg.mu.Unlock()
		if txid != "" {
			pg.Toast.Notify(values.String(values.StrTxSent))
		}
		pg.refreshSoon()
	}()
}

// setFieldErr puts err under the form field it names: the amount, for one the
// send would leave as dust or the funds do not cover, or the address, for one
// the wallet does not take; false for any other. pg.mu is held.
func (pg *CoinPage) setFieldErr(err error) bool {
	switch {
	case errors.Is(err, libwallet.ErrTradingAmountTooSmall):
		pg.amountErr = values.String(values.StrInvalidAmount)
	case errors.Is(err, libwallet.ErrTradingInsufficientFunds):
		pg.amountErr = values.String(values.StrInsufficientFund)
	case err != nil && err.Error() == utils.ErrInvalidAddress:
		pg.addrErr = values.String(values.StrInvalidAddress)
	default:
		return false
	}
	return true
}

// sendCoins checks the startup password, a wrong one returned as its field's
// error, then sends.
func sendCoins(mgr coinBackend, symbol, addr string, atoms uint64, subtract bool, startup string) (txid, startupErr string, err error) {
	if err := mgr.VerifyStartupPassphrase(startup); err != nil {
		if err.Error() != utils.ErrInvalidPassphrase {
			return "", "", err
		}
		return "", values.String(values.StrTradingStartupInvalid), nil
	}
	txid, err = mgr.TradingCoinSend(symbol, addr, atoms, subtract, startup)
	return txid, "", err
}

// estimateFee asks core for the fee of the send the form holds, off the
// frame; a later estimate replaces it.
func (pg *CoinPage) estimateFee(addr string) {
	atoms, err := parseCoinAmount(pg.amount.Editor.Text())
	pg.mu.Lock()
	pg.feeSeq++
	seq := pg.feeSeq
	pg.fee = ""
	pg.mu.Unlock()
	if err != nil || addr == "" {
		return
	}
	subtract := pg.subtract.Value
	go func() {
		fee, valid, err := pg.be.TradingCoinSendFee(pg.symbol, addr, atoms, subtract)
		line := ""
		if err == nil && valid {
			line = coinAmount(fee, pg.symbol)
		}
		if err == nil && !valid {
			err = errors.New(utils.ErrInvalidAddress)
		}
		pg.mu.Lock()
		if seq == pg.feeSeq {
			pg.fee = line
			pg.setFieldErr(err)
		}
		pg.mu.Unlock()
		pg.reload()
	}()
}

// Layout draws the page.
func (pg *CoinPage) Layout(gtx C) D {
	pg.startReads()
	pg.mu.Lock()
	st, tab := pg.state, pg.tab
	pg.mu.Unlock()
	return layout.UniformInset(values.MarginPadding24).Layout(gtx, func(gtx C) D {
		return pg.chrome.layout(gtx, pg.ParentWindow(), st.running, func(gtx C) D {
			return pg.Theme.List(pg.list).Layout(gtx, 1, func(gtx C, _ int) D {
				var body layout.Widget
				switch tab {
				case values.StrSend:
					body = pg.layoutSend
				case values.StrReceive:
					body = pg.layoutReceive
				case values.StrTransactions:
					body = func(gtx C) D { return pg.layoutTxs(gtx, st.txs, true) }
				default:
					body = func(gtx C) D { return pg.layoutInfo(gtx, st) }
				}
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						if st.err == nil {
							return D{}
						}
						l := pg.Theme.Body2(errLine(st.err))
						l.Color = pg.Theme.Color.Danger
						return layout.Inset{Bottom: values.MarginPadding16}.Layout(gtx, l.Layout)
					}),
					layout.Rigid(body),
				)
			})
		})
	})
}

func (pg *CoinPage) heading(text string) layout.Widget {
	l := pg.Theme.H6(text)
	l.Font.Weight = font.SemiBold
	return func(gtx C) D { return layout.Inset{Bottom: values.MarginPadding12}.Layout(gtx, l.Layout) }
}

// row is a label with its value at the right.
func (pg *CoinPage) row(label, value string) layout.FlexChild {
	return layout.Rigid(func(gtx C) D {
		return layout.Inset{Bottom: values.MarginPadding8}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.Theme.Body1(label).Layout),
				layout.Rigid(pg.Theme.Body1(value).Layout),
			)
		})
	})
}

func (pg *CoinPage) layoutInfo(gtx C, st coinState) D {
	w := st.wallet
	if w == nil {
		return D{}
	}
	sync := syncLine(w)
	amt := func(a uint64) string { return coinAmount(a, pg.symbol) }
	bal := balanceRows(w) // the total first, then its parts
	rows := []layout.FlexChild{
		layout.Rigid(pg.heading(pg.symbol)),
		pg.row(values.String(bal[0].label), amt(bal[0].atoms)),
		pg.row(values.String(values.StrWalletStatus), sync),
		layout.Rigid(layout.Spacer{Height: values.MarginPadding16}.Layout),
		layout.Rigid(pg.heading(strings.TrimSuffix(values.String(values.StrBalance), ":"))),
	}
	for _, b := range bal[1:] {
		rows = append(rows, pg.row(values.String(b.label), amt(b.atoms)))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, append(rows,
		layout.Rigid(layout.Spacer{Height: values.MarginPadding16}.Layout),
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.heading(values.String(values.StrRecentTransactions))),
				layout.Rigid(func(gtx C) D {
					return pg.viewAll.Layout(gtx, pg.Theme.Body2(values.String(values.StrViewAll)).Layout)
				}),
			)
		}),
		layout.Rigid(func(gtx C) D { return pg.layoutTxs(gtx, st.txs, false) }),
	)...)
}

// balanceRow is a row of Info's balance: a values key and its atoms.
type balanceRow struct {
	label string
	atoms uint64
}

// balanceRows are Info's balance rows: the total, then its parts as core
// splits the balance.
func balanceRows(w *libwallet.CoinWallet) []balanceRow {
	return []balanceRow{
		{values.StrTotalBalance, w.Total()},
		{values.StrLabelSpendable, w.Available},
		{values.StrImmature, w.Immature},
		{values.StrLockedInOrders, w.OrderLocked},
		{values.StrInSwapContracts, w.ContractLocked},
		{values.StrInBonds, w.BondLocked},
		{values.StrReservedForBondRenewal, w.BondReserves},
	}
}

// syncLine is Info's wallet status: Synced, or the blocks fetched so far.
func syncLine(w *libwallet.CoinWallet) string {
	if w.Synced {
		return values.String(values.StrSynced)
	}
	return values.String(values.StrBlockHeaderFetched) + " " + values.StringF(values.StrBlockHeaderFetchedCount, w.Blocks, w.TargetHeight)
}

// errLine is an error's line on the page, in the user's language.
func errLine(err error) string { return values.TranslateErr(err.Error()) }

// txRow is a transaction row's text: its kind, its amount, and its date or
// Pending.
func txRow(tx libwallet.CoinTx, symbol string) (kind, amount, when string) {
	when = values.String(values.StrPending)
	if !tx.Time.IsZero() {
		when = tx.Time.Local().Format("2006-01-02 15:04")
	}
	return txKind(tx), coinAmount(tx.Atoms, symbol), when
}

// pagerArrows says which of Transactions' arrows show on page (from 1): back
// past the first, forward while a next page exists.
func pagerArrows(page int, more bool) (prev, next bool) { return page > 1, more }

// arrow pads a pager arrow, so its click area is more than the glyph.
func arrow(l cryptomaterial.Label) layout.Widget {
	return func(gtx C) D { return layout.UniformInset(values.MarginPadding8).Layout(gtx, l.Layout) }
}

// txKind is a transaction row's label.
func txKind(tx libwallet.CoinTx) string {
	if tx.Received {
		return values.String(values.StrReceived)
	}
	return values.String(values.StrSent)
}

func (pg *CoinPage) layoutReceive(gtx C) D {
	pg.mu.Lock()
	qr, addr := pg.qr, pg.qrFor
	pg.mu.Unlock()
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(pg.heading(values.String(values.StrReceive))),
		layout.Rigid(pg.Theme.Body1(values.String(values.StrMyAddress)).Layout),
		layout.Rigid(func(gtx C) D {
			if qr == nil {
				return D{}
			}
			return layout.Inset{Top: values.MarginPadding12, Bottom: values.MarginPadding12}.Layout(gtx, func(gtx C) D {
				return pg.Theme.ImageIcon(gtx, qr, 150)
			})
		}),
		layout.Rigid(pg.Theme.Body1(addr).Layout),
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: values.MarginPadding12}.Layout(gtx, func(gtx C) D {
				return layout.Flex{}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						return pg.copyAddr.Layout(gtx, pg.Theme.Body2(values.String(values.StrCopy)).Layout)
					}),
					layout.Rigid(layout.Spacer{Width: values.MarginPadding24}.Layout),
					layout.Rigid(func(gtx C) D {
						return pg.nextAddr.Layout(gtx, pg.Theme.Body2(values.String(values.StrNextAddress)).Layout)
					}),
				)
			})
		}),
	)
}

func (pg *CoinPage) layoutSend(gtx C) D {
	pg.mu.Lock()
	fee, sendErr := pg.fee, pg.sendErr
	pg.mu.Unlock()
	gap := layout.Rigid(layout.Spacer{Height: values.MarginPadding12}.Layout)
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(pg.heading(values.String(values.StrSend))),
		layout.Rigid(pg.address.Layout),
		gap,
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.amount.Layout),
				layout.Rigid(layout.Spacer{Width: values.MarginPadding8}.Layout),
				layout.Rigid(pg.max.Layout),
			)
		}),
		layout.Rigid(pg.Theme.CheckBox(&pg.subtract, values.String(values.StrSubtractFeeFromRecipient)).Layout),
		gap,
		pg.row(values.String(values.StrFee), fee),
		gap,
		layout.Rigid(pg.startup.Layout),
		gap,
		layout.Rigid(func(gtx C) D {
			if sendErr == "" {
				return D{}
			}
			l := pg.Theme.Body2(sendErr)
			l.Color = pg.Theme.Color.Danger
			return layout.Inset{Bottom: values.MarginPadding8}.Layout(gtx, l.Layout)
		}),
		layout.Rigid(pg.send.Layout),
	)
}

// layoutTxs lists txs, newest first; paged adds Transactions' pager.
func (pg *CoinPage) layoutTxs(gtx C, txs []libwallet.CoinTx, paged bool) D {
	var rows []layout.FlexChild
	if paged {
		rows = append(rows, layout.Rigid(pg.heading(values.String(values.StrTransactions))))
	}
	if len(txs) == 0 {
		rows = append(rows, layout.Rigid(pg.Theme.Body2(values.String(values.StrNoTransactions)).Layout))
	}
	for _, tx := range txs {
		kind, amount, when := txRow(tx, pg.symbol)
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: values.MarginPadding8}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, pg.Theme.Body1(kind).Layout),
					layout.Flexed(1, pg.Theme.Body1(amount).Layout),
					// Flexed, as the others: a short status beside a date
					// would move the amount column.
					layout.Flexed(1, func(gtx C) D {
						l := pg.Theme.Body2(when)
						l.Alignment = text.End
						return l.Layout(gtx)
					}),
				)
			})
		}))
	}
	if paged {
		pg.mu.Lock()
		page := len(pg.pages)
		prev, next := pagerArrows(page, pg.state.more)
		pg.mu.Unlock()
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: values.MarginPadding12}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						if !prev {
							return D{}
						}
						return pg.prevPage.Layout(gtx, arrow(pg.Theme.Body1("‹")))
					}),
					layout.Rigid(layout.Spacer{Width: values.MarginPadding12}.Layout),
					layout.Rigid(pg.Theme.Body1(strconv.Itoa(page)).Layout),
					layout.Rigid(layout.Spacer{Width: values.MarginPadding12}.Layout),
					layout.Rigid(func(gtx C) D {
						if !next {
							return D{}
						}
						return pg.nextPage.Layout(gtx, arrow(pg.Theme.Body1("›")))
					}),
				)
			})
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}
