package trading

import (
	"errors"
	"image/color"
	"strconv"
	"sync"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// BondPageID is the Bond page's ID.
const BondPageID = "TradingBond"

const bondTime = "2006-01-02 15:04"

// bondBackend is what the page asks of libwallet; the AssetsManager.
type bondBackend interface {
	TradingRunning() bool
	TradingBondStatus() (*libwallet.BondStatus, error)
	PostFirstBond(symbol string, atoms uint64, startupPass string) error
	SetBondRenewal(on bool, symbol string, atoms uint64) error
	SetBondCoin(symbol string, atoms uint64) error
	CoverPenalties(penalties uint16, symbol string, atoms uint64) error
	SetVARDEXAccountDisabled(disabled bool, startupPass string) error
	VerifyStartupPassphrase(pass string) error
}

// BondPage is the VARDEX account's bonds: its status, the bond coin, renewal
// and the account's disabling (screens.md step 2).
type BondPage struct {
	*app.GenericPageModal
	*load.Load
	readLoop
	be     bondBackend
	chrome *chrome
	list   *widget.List
	// receive opens the Receive page of a BTC or LTC wallet.
	receive func(coin string)

	reads   sync.Mutex // one read at a time, so an older one never lands last
	mu      sync.Mutex
	running bool
	status  *libwallet.BondStatus
	readErr error
	// picked is the bond coin picked with no account, which core keeps none
	// for; refused is a coin a pick was refused in for lack of funds.
	picked, refused string
	busy            bool
	// The errors of the post, the coin's pick and the renewal settings, and
	// the startup field's, which is applied on the frame.
	postErr, coinErr, renewalErr, startupErr string

	startup                            cryptomaterial.Editor
	lastStartup                        string
	post, extra, extraOff              cryptomaterial.Button
	updateRenewal                      cryptomaterial.Button
	renewal                            *cryptomaterial.Switch
	account, receiveLink, shortReceive *cryptomaterial.Clickable
	coins                              map[string]*cryptomaterial.Clickable
}

// NewBondPage opens the Bond page; receive opens a coin's Receive page.
func NewBondPage(l *load.Load, receive func(coin string)) *BondPage {
	return newBondPage(l, l.AssetsManager, receive)
}

func newBondPage(l *load.Load, be bondBackend, receive func(coin string)) *BondPage {
	pg := &BondPage{
		GenericPageModal: app.NewGenericPageModal(BondPageID),
		Load:             l,
		readLoop:         newReadLoop(),
		be:               be,
		chrome:           newChrome(l),
		list:             &widget.List{List: layout.List{Axis: layout.Vertical}},
		receive:          receive,
		running:          be.TradingRunning(),
		startup:          l.Theme.EditorPassword(new(widget.Editor), values.String(values.StrStartupPassword)),
		post:             l.Theme.Button(values.String(values.StrPostTheBond)),
		extra:            l.Theme.Button(values.String(values.StrExtraBond)),
		extraOff:         l.Theme.OutlineButton(values.String(values.StrSetToZero)),
		updateRenewal:    l.Theme.Button(values.String(values.StrUpdateBondRenewal)),
		renewal:          l.Theme.Switch(),
		account:          l.Theme.NewClickable(true),
		receiveLink:      l.Theme.NewClickable(true),
		shortReceive:     l.Theme.NewClickable(true),
		coins:            make(map[string]*cryptomaterial.Clickable),
	}
	pg.startup.Editor.SingleLine = true
	return pg
}

// OnNavigatedTo starts reading core while the page shows.
func (pg *BondPage) OnNavigatedTo() { pg.start(pg.refresh) }

// OnNavigatedFrom stops the reads and drops the startup password.
func (pg *BondPage) OnNavigatedFrom() {
	pg.startup.Editor.SetText("")
	pg.lastStartup = ""
	pg.stop()
}

// refresh reads the account's bonds.
func (pg *BondPage) refresh() {
	pg.reads.Lock()
	defer pg.reads.Unlock()
	running := pg.be.TradingRunning()
	var st *libwallet.BondStatus
	var err error
	if running {
		st, err = pg.be.TradingBondStatus()
		running = !errors.Is(err, libwallet.ErrTradingNotRunning)
	}
	pg.mu.Lock()
	pg.running, pg.readErr = running, err
	if err == nil {
		pg.status = st // a failed read keeps the last one under its error
	}
	pg.mu.Unlock()
	pg.reload()
}

func (pg *BondPage) reload() {
	if w := pg.ParentWindow(); w != nil {
		w.Reload()
	}
}

// bondCoin is the coin selected: the account's, or before one the coin
// picked; the first the server lists when it takes no bond in that one.
func bondCoin(st *libwallet.BondStatus, picked string) *libwallet.BondChoice {
	if st.Account {
		picked = st.Coin
	}
	if c := st.Choice(picked); c != nil {
		return c
	}
	if len(st.Choices) > 0 {
		return &st.Choices[0]
	}
	return nil
}

// canPost reports whether the page offers to post a bond: renewal is off, and
// turned on would post one at once.
func canPost(st *libwallet.BondStatus) bool {
	return st.ServerKnown && !st.Disabled && st.TargetTier == 0 && st.Due > 0 && len(st.Choices) > 0
}

// switchesRenewal reports whether the renewal switch works: off always, on
// with a bond coin once logged in. With a bond to post the form's button turns
// renewal on instead, and shows what that posts.
func switchesRenewal(st *libwallet.BondStatus) bool {
	return st.TargetTier > 0 || len(st.Choices) > 0 && !st.AwaitsFirst() && !canPost(st)
}

// act runs a change of the account off the frame, one at a time, then reads
// the account again; failed takes its error, pg.mu held.
func (pg *BondPage) act(change func() error, failed func(error)) {
	pg.mu.Lock()
	if pg.busy {
		pg.mu.Unlock()
		return
	}
	pg.busy = true
	pg.postErr, pg.coinErr, pg.renewalErr, pg.refused = "", "", "", ""
	pg.mu.Unlock()
	go func() {
		err := change()
		pg.refresh()
		pg.mu.Lock()
		pg.busy = false
		if err != nil {
			failed(err)
		}
		pg.mu.Unlock()
		pg.reload()
	}()
}

// pick selects a bond coin. With an account it is core's setting, refused
// while renewal is on and the coin lacks the funds.
func (pg *BondPage) pick(st *libwallet.BondStatus, c *libwallet.BondChoice) {
	if !st.Account {
		pg.mu.Lock()
		pg.picked, pg.postErr = c.Symbol, ""
		pg.mu.Unlock()
		return
	}
	if c.Symbol == st.Coin {
		pg.mu.Lock()
		pg.refused, pg.coinErr = "", ""
		pg.mu.Unlock()
		return
	}
	pg.act(func() error { return pg.be.SetBondCoin(c.Symbol, c.Amount) }, func(err error) {
		if errors.Is(err, libwallet.ErrTradingInsufficientFunds) {
			pg.refused = c.Symbol
		}
		pg.coinErr = bondErrLine(err)
	})
}

// postBond posts the account's first bond, or, for an account with renewal
// off, turns it on, which posts those due.
func (pg *BondPage) postBond(st *libwallet.BondStatus, c *libwallet.BondChoice, startup string) {
	failed := func(err error) { pg.postErr = bondErrLine(err) }
	if st.Account {
		pg.act(func() error { return pg.be.SetBondRenewal(true, c.Symbol, c.Amount) }, failed)
		return
	}
	pg.act(func() error {
		if err := pg.be.VerifyStartupPassphrase(startup); err != nil {
			return err
		}
		return pg.be.PostFirstBond(c.Symbol, c.Amount, startup)
	}, func(err error) {
		if err.Error() == utils.ErrInvalidPassphrase {
			pg.startupErr = values.String(values.StrTradingStartupInvalid)
			return
		}
		failed(err)
	})
}

// setRenewal turns bond renewal on, in the account's coin, or off, which
// needs no coin: the server's list of them may be empty.
func (pg *BondPage) setRenewal(st *libwallet.BondStatus, on bool) {
	var symbol string
	var atoms uint64
	if on {
		c := bondCoin(st, "")
		if c == nil {
			return // the switch does not turn on without one
		}
		symbol, atoms = c.Symbol, c.Amount
	}
	pg.act(func() error { return pg.be.SetBondRenewal(on, symbol, atoms) }, func(err error) { pg.renewalErr = bondErrLine(err) })
}

// bondErrLine is a refused change's line.
func bondErrLine(err error) string {
	switch {
	case errors.Is(err, libwallet.ErrTradingInsufficientFunds):
		return values.String(values.StrNotEnoughAvailable)
	case errors.Is(err, libwallet.ErrTradingActiveOrder):
		return values.String(values.StrDisableRefusedActiveOrder)
	case errors.Is(err, libwallet.ErrTradingNoServer):
		return values.String(values.StrCannotReachServer)
	case errors.Is(err, libwallet.ErrTradingNotLoggedIn):
		return values.String(values.StrBondNotLoggedIn)
	case errors.Is(err, libwallet.ErrTradingBondAmount):
		return values.String(values.StrBondAmountChanged)
	case errors.Is(err, libwallet.ErrTradingBalanceUnread):
		return values.String(values.StrBalanceUnread)
	}
	return errLine(err)
}

// toggleAccount asks the startup password, then disables or enables the
// VARDEX account.
func (pg *BondPage) toggleAccount(disable bool) {
	m := modal.NewCreatePasswordModal(pg.Load).
		EnableName(false).
		EnableConfirmPassword(false).
		Title(accountRow(!disable)).
		PasswordHint(values.String(values.StrStartupPassword)).
		SetPositiveButtonCallback(func(_, startup string, pm *modal.CreatePasswordModal) bool {
			field, line := pg.setDisabled(disable, startup)
			pm.SetPasswordError(field)
			pm.SetError(line)
			return field+line == ""
		})
	if !disable {
		m.SetDescription(values.String(values.StrEnableMayPostBond))
	}
	m.SetPasswordTitleVisibility(false)
	m.AlwaysShowPasswordHint()
	pg.ParentWindow().ShowModal(m)
}

// setDisabled disables or enables the account; it returns the error for the
// password field, or the dialog's.
func (pg *BondPage) setDisabled(disable bool, startup string) (field, line string) {
	defer pg.refreshSoon()
	if err := pg.be.VerifyStartupPassphrase(startup); err != nil {
		if err.Error() == utils.ErrInvalidPassphrase {
			return values.String(values.StrTradingStartupInvalid), ""
		}
		return "", errLine(err)
	}
	if err := pg.be.SetVARDEXAccountDisabled(disable, startup); err != nil {
		return "", bondErrLine(err)
	}
	return "", ""
}

// accountRow is the row that disables the account, or enables a disabled one.
func accountRow(disabled bool) string {
	if disabled {
		return values.String(values.StrEnableVARDEXAccount)
	}
	return values.String(values.StrDisableVARDEXAccount)
}

// HandleUserInteractions runs the page's clicks.
func (pg *BondPage) HandleUserInteractions(gtx C) {
	pg.mu.Lock()
	st, busy, picked, refused := pg.status, pg.busy, pg.picked, pg.refused
	startupErr, stale := pg.startupErr, pg.readErr != nil
	pg.startupErr = ""
	pg.mu.Unlock()
	if s := pg.startup.Editor.Text(); s != pg.lastStartup {
		pg.lastStartup = s
		pg.startup.SetError("")
	}
	if startupErr != "" {
		pg.startup.SetError(startupErr)
	}
	if st == nil {
		return
	}
	sel := bondCoin(st, picked)
	pg.post.SetEnabled(!busy && sel != nil && !sel.Unread && st.Missing(sel) == 0)
	locked := busy || st.AwaitsFirst()
	pg.extraOff.SetEnabled(!locked)
	pg.renewal.SetEnabled(!busy && switchesRenewal(st))
	if pg.renewal.Changed(gtx) {
		pg.setRenewal(st, pg.renewal.IsChecked())
	} else if !busy {
		pg.renewal.SetChecked(st.TargetTier > 0)
	}
	for i := range st.Choices {
		if c := &st.Choices[i]; pg.coinClick(c.Symbol).Clicked(gtx) && !locked {
			pg.pick(st, c)
		}
	}
	if pg.post.Clicked(gtx) && pg.post.Enabled() {
		pg.postBond(st, sel, pg.startup.Editor.Text())
		pg.startup.Editor.SetText("")
	}
	pg.updateRenewal.SetEnabled(!locked)
	if pg.updateRenewal.Clicked(gtx) && !locked && !stale {
		if c := st.RenewalCapped(); c != nil {
			pg.act(func() error { return pg.be.SetBondCoin(c.Symbol, c.Amount) }, func(err error) { pg.renewalErr = bondErrLine(err) })
		}
	}
	if pg.extraOff.Clicked(gtx) && !locked {
		pg.act(func() error { return pg.be.CoverPenalties(0, "", 0) }, func(err error) { pg.renewalErr = bondErrLine(err) })
	}
	// The dialog shows st: not while a change is under way, or after a read
	// failed, when st may be older than the coin and renewal core holds.
	if pg.extra.Clicked(gtx) && !locked && !stale {
		if c, needs, ok := st.ExtraBond(); ok {
			pg.ParentWindow().ShowModal(newExtraBondModal(pg.Load, st, c, needs, pg.receive, func() error {
				defer pg.refreshSoon()
				return pg.be.CoverPenalties(st.Penalties, c.Symbol, c.Amount)
			}))
		}
	}
	if pg.account.Clicked(gtx) {
		pg.toggleAccount(!st.Disabled)
	}
	if pg.receiveLink.Clicked(gtx) {
		if c := depositCoin(st, picked, refused); c != nil {
			pg.receive(c.Symbol)
		}
	}
	if pg.shortReceive.Clicked(gtx) {
		pg.receive(st.Coin)
	}
}

func (pg *BondPage) coinClick(symbol string) *cryptomaterial.Clickable {
	if pg.coins[symbol] == nil {
		pg.coins[symbol] = pg.Theme.NewClickable(true)
	}
	return pg.coins[symbol]
}

// depositCoin is the coin the Bond coin card names a deposit for: a pick
// refused for lack of funds, or else the coin the form posts in, while it
// lacks them.
func depositCoin(st *libwallet.BondStatus, picked, refused string) *libwallet.BondChoice {
	c := st.Choice(refused)
	if c == nil && canPost(st) {
		c = bondCoin(st, picked)
	}
	if c == nil || st.Missing(c) == 0 {
		return nil
	}
	return c
}

// Layout draws the page.
func (pg *BondPage) Layout(gtx C) D {
	// Home passes a page over this one on to its OnNavigatedFrom, not its
	// return.
	pg.start(pg.refresh)
	pg.mu.Lock()
	running, st, readErr, picked, refused := pg.running, pg.status, pg.readErr, pg.picked, pg.refused
	postErr, coinErr, renewalErr := pg.postErr, pg.coinErr, pg.renewalErr
	pg.mu.Unlock()
	return layout.UniformInset(values.MarginPadding24).Layout(gtx, func(gtx C) D {
		return pg.chrome.layout(gtx, pg.ParentWindow(), running, func(gtx C) D {
			var cards []layout.Widget
			if readErr != nil {
				cards = append(cards, pg.danger(errLine(readErr)))
			}
			if st != nil {
				if st.Suspended() {
					cards = append(cards, pg.suspendedCard(st))
				}
				cards = append(cards, pg.statusCard(st, bondCoin(st, picked), postErr))
				if len(st.Choices) > 0 {
					cards = append(cards, pg.coinCard(st, bondCoin(st, picked), depositCoin(st, picked, refused), coinErr))
				}
				if st.Account && st.ServerKnown {
					cards = append(cards, pg.renewalCard(st, renewalErr))
				}
				if st.Account {
					cards = append(cards, pg.accountCard(st.Disabled))
				}
			}
			return pg.Theme.List(pg.list).Layout(gtx, len(cards), func(gtx C, i int) D {
				return layout.Inset{Bottom: values.MarginPadding10}.Layout(gtx, cards[i])
			})
		})
	})
}

// card draws rows one under another on a card, with a border when it has a
// color.
func (pg *BondPage) card(border color.NRGBA, rows ...layout.Widget) layout.Widget {
	return func(gtx C) D {
		children := make([]layout.FlexChild, len(rows))
		for i, row := range rows {
			children[i] = layout.Rigid(func(gtx C) D {
				return layout.Inset{Top: values.MarginPadding6, Bottom: values.MarginPadding6}.Layout(gtx, row)
			})
		}
		return cryptomaterial.LinearLayout{
			Width:       cryptomaterial.MatchParent,
			Height:      cryptomaterial.WrapContent,
			Orientation: layout.Vertical,
			Background:  pg.Theme.Color.Surface,
			Padding:     layout.UniformInset(values.MarginPadding16),
			Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(14), Color: border, Width: values.MarginPadding2},
		}.Layout(gtx, children...)
	}
}

func (pg *BondPage) heading(text string) cryptomaterial.Label {
	l := pg.Theme.H6(text)
	l.Font.Weight = font.SemiBold
	return l
}

func (pg *BondPage) danger(text string) layout.Widget {
	l := pg.Theme.Body2(text)
	l.Color = pg.Theme.Color.Danger
	return l.Layout
}

// row is cells of equal width.
func (pg *BondPage) row(cells ...string) layout.Widget {
	return func(gtx C) D {
		children := make([]layout.FlexChild, len(cells))
		for i, cell := range cells {
			children[i] = layout.Flexed(1, pg.Theme.Body2(cell).Layout)
		}
		return layout.Flex{}.Layout(gtx, children...)
	}
}

// suspendedCard is an account whose penalties took its tier below 1: why,
// and the extra bonds that let it trade, unless they are set already.
func (pg *BondPage) suspendedCard(st *libwallet.BondStatus) layout.Widget {
	title := pg.heading(values.String(values.StrVARDEXAccountSuspended))
	title.Color = pg.Theme.Color.Danger
	rows := []layout.Widget{title.Layout}
	for _, r := range suspendedRows(st) {
		rows = append(rows, pg.row(r[0], r[1]))
	}
	if text := suspendedWayOut(st); text != "" {
		rows = append(rows, pg.Theme.Body2(text).Layout, pg.extra.Layout)
	}
	return pg.card(pg.Theme.Color.Danger, rows...)
}

// suspendedRows are the penalties, the score and the last penalty, if core
// holds one.
func suspendedRows(st *libwallet.BondStatus) [][2]string {
	rows := [][2]string{
		{values.String(values.StrPenalties), strconv.Itoa(int(st.Penalties))},
		{values.String(values.StrScore), strconv.Itoa(int(st.Score))},
	}
	if p := st.LastPenalty; p != nil {
		at := p.Time.Local().Format(bondTime)
		if p.Rule != "" {
			at = p.Rule + ", " + at
		}
		rows = append(rows, [2]string{values.String(values.StrLastPenalty), at})
	}
	return rows
}

// suspendedWayOut names the extra bonds and their balance; empty once core
// covers the penalties, or while it did not read the coin's wallet.
func suspendedWayOut(st *libwallet.BondStatus) string {
	c, needs, ok := st.ExtraBond()
	if !ok || st.TargetTier > 0 && st.PenaltyComps >= st.Penalties {
		return ""
	}
	return values.StringF(values.StrSuspendedWayOut, st.ExtraBonds(), coinAmount(c.Amount, c.Symbol), coinAmount(needs, c.Symbol))
}

// statusCard is the form that posts a bond, when there is one to post, and
// the account's bonds.
func (pg *BondPage) statusCard(st *libwallet.BondStatus, sel *libwallet.BondChoice, postErr string) layout.Widget {
	rows := []layout.Widget{pg.heading(values.String(values.StrBond)).Layout}
	line := func(key string) { rows = append(rows, pg.Theme.Body2(values.String(key)).Layout) }
	if st.Disabled {
		line(values.StrVARDEXAccountDisabled)
	}
	switch {
	case !st.ServerKnown:
		if !st.Disabled {
			line(values.StrCannotReachServer)
		}
		return pg.card(color.NRGBA{}, rows...)
	case canPost(st):
		line(values.StrPickBondCoin)
		rows = append(rows,
			pg.row(values.String(values.StrBond), coinAmount(st.NextBonds()*sel.Amount, sel.Symbol)),
			pg.row(values.String(values.StrLockedUntilAbout), time.Now().Add(st.Lifetime).Format(bondTime)),
		)
		if st.Account {
			line(values.StrRenewalTurnsOn)
		} else {
			rows = append(rows, pg.startup.Layout)
		}
	}
	if postErr != "" {
		rows = append(rows, pg.danger(postErr))
	}
	if canPost(st) {
		rows = append(rows, pg.post.Layout)
		if st.NoBond() {
			return pg.card(color.NRGBA{}, rows...)
		}
	}
	for _, p := range st.Pending {
		rows = append(rows, func(gtx C) D {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(pg.Theme.Body2(values.StringF(values.StrWaitingForConfirmations, p.Confs, p.Required)).Layout),
				layout.Rigid(layout.Spacer{Height: values.MarginPadding8}.Layout),
				layout.Rigid(pg.Theme.ProgressBar(confirmed(p)).Layout),
			)
		})
	}
	if len(st.Live)+len(st.Expired) > 0 || len(st.Pending) == 0 {
		rows = append(rows,
			pg.row(values.String(values.StrBondedTier), strconv.FormatInt(st.BondedTier, 10)),
			pg.row(values.String(values.StrEffectiveTier), strconv.FormatInt(st.EffectiveTier, 10)),
		)
	}
	for _, t := range bondTables(st) {
		title := pg.Theme.Body1(t.title)
		title.Font.Weight = font.SemiBold
		rows = append(rows, title.Layout)
		for _, r := range t.rows {
			rows = append(rows, pg.row(r...))
		}
	}
	return pg.card(color.NRGBA{}, rows...)
}

// confirmed is a pending bond's confirmations in percent.
func confirmed(p libwallet.PendingBond) int {
	if p.Required == 0 {
		return 0
	}
	return int(min(p.Confs, p.Required) * 100 / p.Required)
}

// bondTable is a table of bonds, its first row the column heads.
type bondTable struct {
	title string
	rows  [][]string
}

// bondTables are the live bonds and those waiting for their refund.
func bondTables(st *libwallet.BondStatus) []bondTable {
	var tables []bondTable
	for _, t := range []struct {
		title   string
		expires string
		bonds   []libwallet.TradingBond
	}{
		{values.StrLiveBonds, values.String(values.StrExpiresOnServer), st.Live},
		{values.StrExpiredBonds, "", st.Expired},
	} {
		if len(t.bonds) == 0 {
			continue
		}
		table := bondTable{values.String(t.title), [][]string{{values.String(values.StrCoin), values.String(values.StrAmount), t.expires, values.String(values.StrRefundDate)}}}
		for _, b := range t.bonds {
			var expires string
			if t.expires != "" {
				expires = b.RefundAfter.Add(-st.BondExpiry).Local().Format(bondTime)
			}
			table.rows = append(table.rows, []string{b.Symbol, coinAmount(b.Atoms, b.Symbol), expires, b.RefundAfter.Local().Format(bondTime)})
		}
		tables = append(tables, table)
	}
	return tables
}

// coinCard is the choice of the bond coin; deposit is a coin that lacks the
// funds, if any.
func (pg *BondPage) coinCard(st *libwallet.BondStatus, sel, deposit *libwallet.BondChoice, coinErr string) layout.Widget {
	rows := []layout.Widget{
		pg.heading(values.String(values.StrBondCoin)).Layout,
		func(gtx C) D {
			var options []layout.FlexChild
			for i := range st.Choices {
				c := &st.Choices[i]
				options = append(options, layout.Flexed(1, func(gtx C) D {
					return layout.Inset{Right: values.MarginPadding10}.Layout(gtx, func(gtx C) D { return pg.coinOption(gtx, c, c == sel) })
				}))
			}
			return layout.Flex{}.Layout(gtx, options...)
		},
	}
	if coinErr != "" {
		rows = append(rows, pg.danger(coinErr))
	}
	if deposit != nil {
		rows = append(rows, depositLine(pg.Theme, st, deposit, st.Missing(deposit), values.StrBondFromTradingAccount, pg.receiveLink))
	}
	return pg.card(color.NRGBA{}, append(rows, pg.Theme.Body2(values.String(values.StrBondCoinNextRenewal)).Layout)...)
}

func (pg *BondPage) coinOption(gtx C, c *libwallet.BondChoice, selected bool) D {
	border := pg.Theme.Color.Gray3
	if selected {
		border = pg.Theme.Color.Primary
	}
	name := pg.Theme.Body1(c.Symbol)
	name.Font.Weight = font.SemiBold
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.WrapContent,
		Orientation: layout.Vertical,
		Padding:     layout.UniformInset(values.MarginPadding12),
		Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(8), Color: border, Width: values.MarginPadding2},
		Clickable:   pg.coinClick(c.Symbol),
	}.Layout(gtx,
		layout.Rigid(name.Layout),
		layout.Rigid(pg.Theme.Body2(coinAmount(c.Amount, c.Symbol)).Layout),
		layout.Rigid(pg.Theme.Caption(needsLine(c)).Layout),
	)
}

// needsLine is the balance a bond needs; empty while core did not read the
// coin's wallet.
func needsLine(c *libwallet.BondChoice) string {
	if c.Unread {
		return ""
	}
	return values.StringF(values.StrBondNeeds, coinAmount(c.Amount, c.Symbol), coinAmount(c.FeeBuffer, c.Symbol))
}

// depositLine says where a bond's funds go: the trading account for VAR, in
// varKey's words, or the coin's wallet, with its missing amount and a link to
// its Receive.
func depositLine(th *cryptomaterial.Theme, st *libwallet.BondStatus, c *libwallet.BondChoice, missing uint64, varKey string, link *cryptomaterial.Clickable) layout.Widget {
	if c.Symbol == "VAR" {
		return th.Body2(values.StringF(varKey, st.TradingAccount)).Layout
	}
	text := th.Body2(values.StringF(values.StrBondFromCoinWallet, coinAmount(missing, c.Symbol)))
	to := th.Body2(values.StringF(values.StrCoinReceive, c.Symbol))
	to.Color = th.Color.Primary
	to.Font.Weight = font.SemiBold
	return func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(text.Layout),
			layout.Rigid(func(gtx C) D { return link.Layout(gtx, to.Layout) }),
		)
	}
}

// renewalCard is the renewal switch, the line for a next bond core lacks the
// funds for, and the penalties covered with extra bonds.
func (pg *BondPage) renewalCard(st *libwallet.BondStatus, renewalErr string) layout.Widget {
	rows := []layout.Widget{
		func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.heading(values.String(values.StrBondRenewal)).Layout),
				layout.Rigid(pg.renewal.Layout),
			)
		},
		pg.Theme.Body2(values.String(values.StrBondRenewalOff)).Layout,
	}
	if renewalErr != "" {
		rows = append(rows, pg.danger(renewalErr))
	}
	if c, needs := st.RenewalShort(); c != nil {
		have := c.Available + c.Reserved
		rows = append(rows,
			pg.danger(values.StringF(values.StrTradingNextBondShort, coinAmount(needs, c.Symbol), coinAmount(have, c.Symbol))),
			depositLine(pg.Theme, st, c, needs-have, values.StrSendVARFirst, pg.shortReceive),
		)
	}
	if c := st.RenewalCapped(); c != nil {
		rows = append(rows, pg.danger(values.StringF(values.StrRenewalCapped, coinAmount(c.Amount, c.Symbol))), pg.updateRenewal.Layout)
	}
	if st.PenaltyComps > 0 {
		rows = append(rows, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.Theme.Body1(values.StringF(values.StrExtraBondCover, st.PenaltyComps)).Layout),
				layout.Rigid(pg.extraOff.Layout),
			)
		})
	}
	return pg.card(color.NRGBA{}, rows...)
}

func (pg *BondPage) accountCard(disabled bool) layout.Widget {
	return func(gtx C) D {
		return pg.account.Layout(gtx, pg.card(color.NRGBA{}, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.Theme.Body1(accountRow(disabled)).Layout),
				layout.Rigid(func(gtx C) D {
					return pg.Theme.NewIcon(pg.Theme.Icons.ChevronRight).LayoutTransform(gtx, pg.IsMobileView(), values.MarginPadding24)
				}),
			)
		}))
	}
}
