package trading

import (
	"errors"
	"fmt"
	"image"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/device"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/notification"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// fakeBond is libwallet to the Bond page: it records each change asked for.
type fakeBond struct {
	mu        sync.Mutex
	status    libwallet.BondStatus
	err       error // each change's
	verifyErr error
	readErr   error // the status read's
	calls     []string
	received  []string
}

func (f *fakeBond) TradingRunning() bool { return true }

func (f *fakeBond) TradingBondStatus() (*libwallet.BondStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.status
	return &st, f.readErr
}

func (f *fakeBond) call(format string, a ...any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
	return f.err
}

func (f *fakeBond) PostFirstBond(symbol string, atoms uint64, pass string) error {
	return f.call("post %s %d %s", symbol, atoms, pass)
}
func (f *fakeBond) SetBondRenewal(on bool, symbol string, atoms uint64) error {
	return f.call("renewal %v %s %d", on, symbol, atoms)
}
func (f *fakeBond) SetBondCoin(symbol string, atoms uint64) error {
	return f.call("coin %s %d", symbol, atoms)
}
func (f *fakeBond) CoverPenalties(n uint16, symbol string, atoms uint64) error {
	return f.call("cover %d %s %d", n, symbol, atoms)
}
func (f *fakeBond) SetVARDEXAccountDisabled(disabled bool, pass string) error {
	return f.call("disabled %v %s", disabled, pass)
}
func (f *fakeBond) VerifyStartupPassphrase(string) error { return f.verifyErr }

// took returns the changes asked for since the last call.
func (f *fakeBond) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// bondStatus is an account at tier 1 with a live VAR bond, renewal on and
// funded; BTC is funded for a bond, LTC is not.
func bondStatus() libwallet.BondStatus {
	return libwallet.BondStatus{
		ServerKnown: true, Account: true, TradingAccount: "Trading",
		BondedTier: 1, EffectiveTier: 1, TargetTier: 1, Coin: "VAR",
		BondExpiry: time.Hour, Lifetime: 48 * time.Hour,
		Live: []libwallet.TradingBond{{Symbol: "VAR", Atoms: 10e8, RefundAfter: time.Date(2027, 2, 3, 4, 5, 0, 0, time.Local)}},
		Choices: []libwallet.BondChoice{
			{Symbol: "VAR", Amount: 10e8, FeeBuffer: 1e6, Reserved: 10e8 + 1e6},
			{Symbol: "BTC", Amount: 30_000, FeeBuffer: 500, Available: 60_500},
			{Symbol: "LTC", Amount: 2_500_000, FeeBuffer: 1000, Available: 1_000_000},
		},
	}
}

// noAccount is before the first bond; core's bond coin is then a zero ID.
func noAccount() libwallet.BondStatus {
	st := bondStatus()
	st.Account, st.Live, st.TargetTier, st.BondedTier, st.EffectiveTier, st.Coin = false, nil, 0, 0, 0, "BTC"
	st.Due, st.OwnDue = 1, 1
	st.Choices[0].Available, st.Choices[0].Reserved = 25e8, 0
	return st
}

func bondPage(t *testing.T, f *fakeBond) *BondPage {
	t.Helper()
	th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
	l := &load.Load{AppInfo: &load.AppInfo{}, Theme: th, Toast: notification.NewToast(th), Device: &device.Device{}}
	pg := newBondPage(l, f, func(coin string) { f.received = append(f.received, coin) })
	pg.refresh()
	bondFrame(pg)
	return pg
}

func bondFrame(pg *BondPage) { pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)}) }

// bondSettle waits for the page's change to finish, then runs a frame.
func bondSettle(t *testing.T, pg *BondPage) {
	t.Helper()
	waitFor(t, "the change did not finish", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return !pg.busy
	})
	bondFrame(pg)
}

func (pg *BondPage) errs() (post, coin, renewal string) {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	return pg.postErr, pg.coinErr, pg.renewalErr
}

// TestBondPageFirst: with no account VAR is selected first, whatever coin
// core's empty account names; a pick stays on the page, and the bond posted is
// the coin's amount with the startup password. A wrong password posts nothing
// and shows under its field; the field clears on every post.
func TestBondPageFirst(t *testing.T) {
	f := &fakeBond{status: noAccount(), verifyErr: errors.New(utils.ErrInvalidPassphrase)}
	pg := bondPage(t, f)
	if sel := bondCoin(pg.status, pg.picked); sel == nil || sel.Symbol != "VAR" {
		t.Errorf("selected %+v before a pick, want VAR", sel)
	}
	pg.coinClick("BTC").Click()
	bondFrame(pg)
	bondFrame(pg)
	if calls := f.took(); len(calls) != 0 {
		t.Errorf("pick with no account: %v", calls)
	}
	pg.startup.Editor.SetText("wrong")
	pg.post.Click()
	bondFrame(pg)
	bondSettle(t, pg)
	if calls := f.took(); len(calls) != 0 || !pg.startup.HasError() || pg.startup.Editor.Text() != "" {
		t.Errorf("wrong password: asked %v, field error %v, field %q", calls, pg.startup.HasError(), pg.startup.Editor.Text())
	}
	f.verifyErr = nil
	pg.startup.Editor.SetText("pass")
	pg.post.Click()
	bondFrame(pg)
	bondSettle(t, pg)
	if calls, want := f.took(), []string{"post BTC 30000 pass"}; !slices.Equal(calls, want) || pg.startup.Editor.Text() != "" {
		t.Errorf("post: %v, want %v; field %q", calls, want, pg.startup.Editor.Text())
	}

	f.err = errors.New("server said no")
	pg.post.Click()
	bondFrame(pg)
	bondSettle(t, pg)
	if post, _, _ := pg.errs(); post != "server said no" {
		t.Errorf("a refused post: %q", post)
	}

	// LTC lacks the funds: Post bond is off.
	f.took()
	pg.coinClick("LTC").Click()
	bondFrame(pg)
	bondFrame(pg)
	pg.post.Click()
	bondFrame(pg)
	bondSettle(t, pg)
	if calls := f.took(); len(calls) != 0 || pg.post.Enabled() {
		t.Errorf("post short of funds: asked %v, button on %v", calls, pg.post.Enabled())
	}
}

// TestBondPageNoBond: an account with no bond and renewal off gets the form;
// posting turns renewal on, with no password. With renewal on core posts the
// bond itself, so there is no form.
func TestBondPageNoBond(t *testing.T) {
	st := bondStatus()
	st.Live, st.TargetTier, st.Coin, st.Due, st.OwnDue = nil, 0, "BTC", 1, 1
	f := &fakeBond{status: st}
	pg := bondPage(t, f)
	if !canPost(pg.status) {
		t.Fatal("no bond, renewal off: no form")
	}
	if switchesRenewal(pg.status) {
		t.Error("the renewal switch posts the form's bond without its amount")
	}
	pg.post.Click()
	bondFrame(pg)
	bondSettle(t, pg)
	if calls, want := f.took(), []string{"renewal true BTC 30000"}; !slices.Equal(calls, want) {
		t.Errorf("post: %v, want %v", calls, want)
	}
	for name, change := range map[string]func(*libwallet.BondStatus){
		"renewal on":       func(st *libwallet.BondStatus) { st.TargetTier = 1 },
		"none to post":     func(st *libwallet.BondStatus) { st.Due = 0 },
		"account disabled": func(st *libwallet.BondStatus) { st.Disabled = true },
		"server unreached": func(st *libwallet.BondStatus) { st.ServerKnown = false },
	} {
		st := st
		change(&st)
		if canPost(&st) {
			t.Errorf("%s: the form shows", name)
		}
	}
	// The last bond waits for its refund: turning renewal on posts the next.
	st.Expired = []libwallet.TradingBond{{}}
	if !canPost(&st) || switchesRenewal(&st) {
		t.Error("a bond expired: the switch posts the next without its amount")
	}
}

// TestBondPagePick: with an account a pick sets core's coin; one core refuses
// for lack of funds names its deposit, until the next pick.
func TestBondPagePick(t *testing.T) {
	f := &fakeBond{status: bondStatus()}
	pg := bondPage(t, f)
	click := func(coin string) []string {
		pg.coinClick(coin).Click()
		bondFrame(pg)
		bondSettle(t, pg)
		return f.took()
	}
	if calls := click("VAR"); len(calls) != 0 {
		t.Errorf("the coin set already: %v", calls)
	}
	if c := depositCoin(pg.status, pg.picked, pg.refused); c != nil {
		t.Errorf("renewal funded: a deposit of %s named", c.Symbol)
	}
	f.err = libwallet.ErrTradingInsufficientFunds
	if calls, want := click("LTC"), []string{"coin LTC 2500000"}; !slices.Equal(calls, want) {
		t.Errorf("LTC, short of funds: %v, want %v", calls, want)
	}
	c := depositCoin(pg.status, pg.picked, pg.refused)
	if c == nil || c.Symbol != "LTC" || pg.status.Missing(c) != 4_001_000 {
		t.Fatalf("LTC, short of funds: deposit %+v", c)
	}
	f.err = nil
	pg.receiveLink.Click()
	bondFrame(pg)
	if !slices.Equal(f.received, []string{"LTC"}) {
		t.Errorf("the deposit's link opened %v, want LTC", f.received)
	}
	if calls, want := click("BTC"), []string{"coin BTC 30000"}; !slices.Equal(calls, want) {
		t.Errorf("BTC: %v, want %v", calls, want)
	}
	f.err = libwallet.ErrTradingInsufficientFunds
	click("LTC")
	click("VAR")
	if c := depositCoin(pg.status, pg.picked, pg.refused); c != nil {
		t.Errorf("back on the coin set: a deposit of %s named", c.Symbol)
	}
	f.err = errors.New("no")
	click("BTC")
	if _, coin, _ := pg.errs(); coin != "no" {
		t.Errorf("a refused pick: %q", coin)
	}

	// With renewal off nothing is reserved, so core takes any coin.
	f.status.TargetTier, f.err = 0, nil
	pg.refresh()
	if calls, want := click("LTC"), []string{"coin LTC 2500000"}; !slices.Equal(calls, want) {
		t.Errorf("LTC with renewal off: %v, want %v", calls, want)
	}
}

// TestBondPageRenewal: the switch follows the account; off works with no bond
// coin on the server's list, on does not.
func TestBondPageRenewal(t *testing.T) {
	f := &fakeBond{status: bondStatus(), err: libwallet.ErrTradingNotLoggedIn}
	pg := bondPage(t, f)
	if !pg.renewal.IsChecked() {
		t.Error("renewal on: the switch is off")
	}
	pg.setRenewal(pg.status, false)
	bondSettle(t, pg)
	if calls, want := f.took(), []string{"renewal false  0"}; !slices.Equal(calls, want) {
		t.Errorf("off: %q, want %q", calls, want)
	}
	if !pg.renewal.IsChecked() {
		t.Error("off refused: the switch stays off")
	}
	noCoins := *pg.status
	noCoins.Choices = nil
	if !switchesRenewal(&noCoins) {
		t.Error("no bond coins: renewal cannot be turned off")
	}
	f.err = nil
	pg.setRenewal(&noCoins, false)
	bondSettle(t, pg)
	if calls, want := f.took(), []string{"renewal false  0"}; !slices.Equal(calls, want) {
		t.Errorf("off, no bond coins: %q, want %q", calls, want)
	}
	noCoins.TargetTier = 0
	if switchesRenewal(&noCoins) {
		t.Error("no bond coins: renewal can be turned on")
	}
	f.err = libwallet.ErrTradingNotLoggedIn
	pg.setRenewal(pg.status, true)
	bondSettle(t, pg)
	if _, _, got := pg.errs(); got != values.String(values.StrBondNotLoggedIn) {
		t.Errorf("on, not logged in: %q", got)
	}
	f.err = libwallet.ErrTradingInsufficientFunds
	pg.setRenewal(pg.status, true)
	bondSettle(t, pg)
	if _, _, got := pg.errs(); got != values.String(values.StrNotEnoughAvailable) {
		t.Errorf("on, short of funds: %q", got)
	}
	f.took()
	f.err, f.status.PenaltyComps = nil, 2
	pg.refresh()
	bondFrame(pg)
	pg.extraOff.Click()
	bondFrame(pg)
	bondSettle(t, pg)
	if calls, want := f.took(), []string{"cover 0  0"}; !slices.Equal(calls, want) {
		t.Errorf("Set to 0: %v, want %v", calls, want)
	}
}

// TestBondPageAwaitsFirst: while the only bond waits for its confirmations,
// core refuses every change but renewal off, so the page asks for no other.
func TestBondPageAwaitsFirst(t *testing.T) {
	st := bondStatus()
	st.Live, st.Pending, st.PenaltyComps = nil, []libwallet.PendingBond{{Symbol: "VAR", Confs: 1, Required: 2}}, 1
	f := &fakeBond{status: st}
	pg := bondPage(t, f)
	click := func() []string {
		pg.coinClick("BTC").Click()
		pg.extraOff.Click()
		bondFrame(pg)
		bondSettle(t, pg)
		return f.took()
	}
	if calls := click(); len(calls) != 0 || !switchesRenewal(pg.status) {
		t.Errorf("the first bond pending: asked %v, renewal can be turned off: %v", calls, switchesRenewal(pg.status))
	}
	off := *pg.status
	off.TargetTier = 0
	if switchesRenewal(&off) {
		t.Error("the first bond pending: renewal can be turned on")
	}
	f.status.Live = bondStatus().Live
	pg.refresh()
	bondFrame(pg)
	if calls := click(); len(calls) != 1 || !switchesRenewal(pg.status) {
		t.Errorf("a renewal pending: asked %v, switch on %v", calls, switchesRenewal(pg.status))
	}
}

// TestBondPageDisable: the account is disabled, or enabled, with the startup
// password; an active order's refusal has its own line.
func TestBondPageDisable(t *testing.T) {
	f := &fakeBond{status: bondStatus()}
	pg := bondPage(t, f)
	if field, line := pg.setDisabled(true, "pass"); field+line != "" {
		t.Errorf("disable: %q %q", field, line)
	}
	if field, line := pg.setDisabled(false, "pass"); field+line != "" {
		t.Errorf("enable: %q %q", field, line)
	}
	if calls, want := f.took(), []string{"disabled true pass", "disabled false pass"}; !slices.Equal(calls, want) {
		t.Errorf("%v, want %v", calls, want)
	}
	f.err = libwallet.ErrTradingActiveOrder
	if _, line := pg.setDisabled(true, "pass"); line != values.String(values.StrDisableRefusedActiveOrder) {
		t.Errorf("with an active order: %q", line)
	}
	f.took()
	f.verifyErr = errors.New(utils.ErrInvalidPassphrase)
	if field, _ := pg.setDisabled(true, "x"); field != values.String(values.StrTradingStartupInvalid) || len(f.took()) != 0 {
		t.Errorf("wrong password: field error %q", field)
	}
	if accountRow(false) != "Disable VARDEX account" || accountRow(true) != "Enable VARDEX account" {
		t.Error("the row does not follow the account")
	}
}

// TestSuspendedView: at a bonded tier of 1 with 1 penalty the suspended view
// shows, naming 1 penalty and one bond's amount; with 0 penalties it does not.
// Once core covers the penalties it offers no second extra bond.
func TestSuspendedView(t *testing.T) {
	st := bondStatus()
	if st.Suspended() {
		t.Error("no penalties: suspended")
	}
	at := time.Date(2027, 1, 2, 3, 4, 0, 0, time.Local)
	two := st
	two.Penalties, two.EffectiveTier, two.ExtraHeld, two.PenaltyComps = 2, 0, 1, 1
	if got, want := suspendedWayOut(&two), "To trade again, post an extra bond for each penalty: 1 × 10 VAR. Needs 20.01 VAR."; got != want {
		t.Errorf("a second penalty: %q, want %q", got, want)
	}
	st.Penalties, st.EffectiveTier, st.Score, st.LastPenalty = 1, 0, -4, &libwallet.Penalty{Rule: "FailureToAct", Time: at}
	if !st.Suspended() {
		t.Fatal("1 penalty at tier 1: not suspended")
	}
	if got, want := suspendedRows(&st), [][2]string{{"Penalties", "1"}, {"Score", "-4"}, {"Last penalty", "FailureToAct, 2027-01-02 03:04"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows %v, want %v", got, want)
	}
	if got, want := suspendedWayOut(&st), "To trade again, post an extra bond for each penalty: 1 × 10 VAR. Needs 20.01 VAR."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	st.LastPenalty = &libwallet.Penalty{Time: at}
	if got := suspendedRows(&st)[2][1]; got != "2027-01-02 03:04" {
		t.Errorf("a penalty with no rule: %q", got)
	}
	st.PenaltyComps = 1
	if got := suspendedWayOut(&st); got != "" {
		t.Errorf("covered: %q", got)
	}
	st.TargetTier = 0
	if suspendedWayOut(&st) == "" {
		t.Error("covered with renewal off, so core posts nothing: no way out")
	}
	st.Disabled = true
	if st.Suspended() {
		t.Error("account disabled: suspended")
	}
}

// TestBondPageRenewalCapped: the update re-sends the bond coin, so its limit
// with it, only while core's limit leaves renewal no room, and not after a
// failed read.
func TestBondPageRenewalCapped(t *testing.T) {
	st := bondStatus()
	st.MaxBonded, st.Choices[0].Bonded, st.Due, st.OwnDue = 4*10e8, 10e8, 1, 1
	f := &fakeBond{status: st}
	pg := bondPage(t, f)
	update := func() []string {
		pg.updateRenewal.Click()
		bondFrame(pg)
		bondSettle(t, pg)
		return f.took()
	}
	if calls := update(); len(calls) != 0 {
		t.Errorf("room for renewal: %q", calls)
	}
	f.mu.Lock()
	f.status.Choices[0].Amount, f.status.Choices[0].Bonded = 35e8, 35e8
	f.readErr = errors.New("unreachable")
	f.mu.Unlock()
	pg.refresh()
	if calls := update(); len(calls) != 0 {
		t.Errorf("after a failed read: %q", calls)
	}
	f.mu.Lock()
	f.readErr = nil
	f.mu.Unlock()
	pg.refresh()
	if calls, want := update(), []string{"coin VAR 3500000000"}; !slices.Equal(calls, want) {
		t.Errorf("capped: %q, want %q", calls, want)
	}
	if got, want := values.StringF(values.StrRenewalCapped, coinAmount(35e8, "VAR")), "The server raised the bond amount to 35 VAR, so trading cannot post the next bond. Update bond renewal to the new amount."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// modalWindow keeps the dialogs the page opens.
type modalWindow struct {
	fakeWindow
	shown []app.Modal
}

func (w *modalWindow) ShowModal(m app.Modal) { w.shown = append(w.shown, m) }

// TestBondPageExtraBond: the Extra bond click opens no dialog while a change
// is under way or after a failed read, as its status may be older than core's
// coin; otherwise its Confirm covers the penalties in the coin it showed.
func TestBondPageExtraBond(t *testing.T) {
	st := bondStatus()
	st.Penalties, st.EffectiveTier = 1, 0
	st.Choices[0].Available = 30e8
	f := &fakeBond{status: st}
	pg := bondPage(t, f)
	win := new(modalWindow)
	pg.OnAttachedToNavigator(win)
	click := func() int {
		pg.extra.Click()
		bondFrame(pg)
		return len(win.shown)
	}
	pg.mu.Lock()
	pg.busy = true
	pg.mu.Unlock()
	if n := click(); n != 0 {
		t.Errorf("a change under way: %d dialogs", n)
	}
	pg.mu.Lock()
	pg.busy = false
	pg.mu.Unlock()
	f.mu.Lock()
	f.readErr = errors.New("unreachable")
	f.mu.Unlock()
	pg.refresh()
	if n := click(); n != 0 {
		t.Errorf("after a failed read: %d dialogs", n)
	}
	f.mu.Lock()
	f.readErr = nil
	f.mu.Unlock()
	pg.refresh()
	if n := click(); n != 1 {
		t.Fatalf("%d dialogs, want 1", n)
	}
	m := win.shown[0].(*extraBondModal)
	f.mu.Lock()
	f.err = errors.New("no") // a refused cover keeps the dialog, never shown here, open
	f.mu.Unlock()
	m.btnConfirm.Click()
	m.Handle(layout.Context{Ops: new(op.Ops)})
	waitFor(t, "no cover", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.calls) > 0
	})
	if calls, want := f.took(), []string{"cover 1 VAR 1000000000"}; !slices.Equal(calls, want) {
		t.Errorf("%q, want %q", calls, want)
	}
}

// TestExtraBondModal: Confirm covers the penalties once; short of funds it
// is off, names the balance available, and links to the coin's Receive.
func TestExtraBondModal(t *testing.T) {
	st := bondStatus()
	st.Coin, st.Penalties, st.EffectiveTier = "BTC", 2, -1
	c, needs, _ := st.ExtraBond()
	if needs != 120_500 {
		t.Fatalf("needs %d", needs)
	}
	pg := bondPage(t, &fakeBond{status: st})
	var confirms int
	var opened string
	open := func() *extraBondModal {
		return newExtraBondModal(pg.Load, &st, c, needs, func(coin string) { opened = coin }, func() error { confirms++; return errors.New("no") })
	}
	m := open()
	if got, want := m.rows(), [][2]string{{"Extra bonds", "2 × 0.0003 BTC"}, {"Balance needed", "0.001205 BTC"}, {"Available", "0.000605 BTC"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows %v, want %v", got, want)
	}
	gtx := layout.Context{Ops: new(op.Ops)}
	m.btnConfirm.Click()
	m.Handle(gtx)
	if confirms != 0 || m.btnConfirm.Enabled() {
		t.Errorf("short of funds: %d confirms, button on %v", confirms, m.btnConfirm.Enabled())
	}

	st.OwnDue = 1
	if got, want := open().rows()[1], [2]string{"Bond", "1 × 0.0003 BTC"}; got != want {
		t.Errorf("the account's own bond due: %v, want %v", got, want)
	}
	st.OwnDue = 0

	c.Available = needs
	m = open()
	if len(m.rows()) != 2 {
		t.Errorf("funded: rows %v", m.rows())
	}
	m.btnConfirm.Click()
	m.Handle(gtx)
	waitFor(t, "no error from the refused confirm", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.err == "no"
	})
	if confirms != 1 {
		t.Errorf("%d confirms, want 1", confirms)
	}
	if opened != "" {
		t.Errorf("Receive of %s opened", opened)
	}
}

// TestBondTables: a live bond with its expiry on the server, ahead of its
// refund date, and an expired one with the refund date alone.
func TestBondTables(t *testing.T) {
	st := bondStatus()
	st.Expired = []libwallet.TradingBond{{Symbol: "LTC", Atoms: 2_500_000, RefundAfter: time.Date(2027, 1, 1, 1, 0, 0, 0, time.Local)}}
	want := []bondTable{
		{"Live bonds", [][]string{{"Coin", "Amount", "Expires on the server", "Refund date"}, {"VAR", "10 VAR", "2027-02-03 03:05", "2027-02-03 04:05"}}},
		{"Expired, waiting for refund", [][]string{{"Coin", "Amount", "", "Refund date"}, {"LTC", "0.025 LTC", "", "2027-01-01 01:00"}}},
	}
	if got := bondTables(&st); !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if got, want := needsLine(&st.Choices[0]), "Needs 2 × 10 VAR + 0.01 VAR"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	for _, c := range []struct {
		confs, required uint32
		want            int
	}{{1, 2, 50}, {3, 2, 100}, {1, 0, 0}} {
		if got := confirmed(libwallet.PendingBond{Confs: c.confs, Required: c.required}); got != c.want {
			t.Errorf("%d of %d: %d%%, want %d%%", c.confs, c.required, got, c.want)
		}
	}
}

var drawnSize = image.Pt(900, 1400)

// TestBondPageDraws draws the page in each state it has.
func TestBondPageDraws(t *testing.T) {
	suspended := bondStatus()
	suspended.Penalties, suspended.EffectiveTier, suspended.PenaltyComps, suspended.Due = 2, -1, 1, 1
	suspended.Choices[0].Reserved = 0
	pending := bondStatus()
	pending.Live, pending.Pending = nil, []libwallet.PendingBond{{Symbol: "VAR", Confs: 1, Required: 2}}
	renewable := bondStatus()
	renewable.TargetTier, renewable.Due, renewable.OwnDue = 0, 1, 1
	for name, st := range map[string]libwallet.BondStatus{
		"about to expire, renewal off": renewable,
		"live":                         bondStatus(), "first bond": noAccount(), "suspended": suspended, "pending": pending,
		"server unreached": {Account: true}, "disabled, no config": {Account: true, Disabled: true},
	} {
		pg := bondPage(t, &fakeBond{status: st})
		gtx := layout.Context{Ops: new(op.Ops), Source: new(input.Router).Source(), Constraints: layout.Exact(drawnSize)}
		if d := pg.Layout(gtx); d.Size != drawnSize {
			t.Errorf("%s: drew %v", name, d.Size)
		}
		pg.OnNavigatedFrom()
	}
}

// TestErrLine: an error Skarb has no text for, which can be the server's, is
// one short line.
func TestErrLine(t *testing.T) {
	if got := errLine(errors.New("a\nb\x1b\u202e c")); got != "a b c" {
		t.Errorf("%q", got)
	}
	if got := errLine(errors.New(strings.Repeat("я", 5000))); got != strings.Repeat("я", 200)+"…" {
		t.Errorf("a long text: %d bytes", len(got))
	}
}
