package wallet

import (
	"errors"
	"fmt"
	"testing"

	"gioui.org/io/key"

	"github.com/monetarium/skarb-wallet/libwallet"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// TestTurnOnStage checks which Trading row a wallet's settings show, and
// whether the sidebar shows the Trading group: the turn-on while trading is
// off, the progress on the wallet turning on while its turn-on runs, then,
// with trading on (core's VAR wallet created), the reset on the trading
// wallet, the switch on the others, and the group.
func TestTurnOnStage(t *testing.T) {
	const this, other, none = 1, 2, -1
	for _, c := range []struct {
		name                   string
		tradingID, turningOnID int
		want                   tradingRow
		group                  bool
	}{
		{"off", none, none, rowTurnOn, false},
		{"turning on with this wallet", none, this, rowProgress, false},
		{"turning on with another wallet", none, other, rowTurnOn, false},
		{"on with this wallet", this, none, rowReset, true},
		{"on with another wallet", other, none, rowSwitch, true},
		// The turn-on marks trading on before it creates the BTC and LTC
		// wallets: the progress stays, and the group waits.
		{"on with this wallet, turn-on still running", this, this, rowProgress, false},
	} {
		if got := tradingRowFor(this, c.tradingID, c.turningOnID); got != c.want {
			t.Errorf("%s: row %v, want %v", c.name, got, c.want)
		}
		if got := tradingGroupShown(c.tradingID, c.turningOnID); got != c.group {
			t.Errorf("%s: Trading group shown %v, want %v", c.name, got, c.group)
		}
	}
}

// TestTradingFlow checks what a click on the Trading row opens: a switch
// shows the new wallet's turn-on refusal before any reset.
func TestTradingFlow(t *testing.T) {
	for _, c := range []struct {
		row     tradingRow
		refused bool
		want    tradingFlow
	}{
		{rowTurnOn, false, flowTurnOn},
		{rowTurnOn, true, flowRefusal},
		{rowSwitch, false, flowSwitch},
		{rowSwitch, true, flowRefusal},
		{rowReset, true, flowReset},
		{rowProgress, false, flowNone},
	} {
		if got := tradingFlowFor(c.row, c.refused); got != c.want {
			t.Errorf("row %v, refused %v: flow %v, want %v", c.row, c.refused, got, c.want)
		}
	}
}

// TestTurnOnProgress checks the turn-on's progress rows: the login, then a
// row per wallet core syncs, each with its state, then the restore; the
// cancel wait shows alone, whatever syncs were reported.
func TestTurnOnProgress(t *testing.T) {
	login := values.String(values.StrLoggingInToVARDEX)
	done := values.String(values.StrDone)
	btc, ltc := values.StringF(values.StrTradingCoinWallet, "BTC"), values.StringF(values.StrTradingCoinWallet, "LTC")
	syncs := []libwallet.WalletSync{{Symbol: "BTC", Progress: 0.456}, {Symbol: "LTC", Progress: 1, Synced: true}}
	synced := []libwallet.WalletSync{{Symbol: "BTC", Progress: 1, Synced: true}, {Symbol: "LTC", Progress: 1, Synced: true}}
	for _, c := range []struct {
		name  string
		stage string
		syncs []libwallet.WalletSync
		want  []progressRow
	}{
		{"not reported yet", "", nil, []progressRow{{login, ""}}},
		{"login", libwallet.TradingStageLogin, nil, []progressRow{{login, ""}}},
		{"login, server", libwallet.TradingStageServer, nil, []progressRow{{login, ""}}},
		{"cancel", libwallet.TradingStageCancel, nil, []progressRow{{values.String(values.StrCancellingOpenOrder), ""}}},
		{"cancel, syncs reported before", libwallet.TradingStageCancel, syncs, []progressRow{{values.String(values.StrCancellingOpenOrder), ""}}},
		{"sync", libwallet.TradingStageSync, syncs, []progressRow{{login, done},
			{btc, values.StringF(values.StrTradingSyncing, 45)}, {ltc, done}}},
		{"restoring", libwallet.TradingStageRestoring, synced, []progressRow{{login, done},
			{btc, done}, {ltc, done}, {values.String(values.StrRestoringVARDEXAccount), ""}}},
	} {
		if got := turnOnRows(c.stage, c.syncs); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}

	// A report without syncs keeps the last ones.
	var st turnOnState
	st.report(libwallet.TradingProgress{Stage: libwallet.TradingStageSync, Syncs: syncs})
	st.report(libwallet.TradingProgress{Stage: libwallet.TradingStageRestoring})
	if stage, got := st.read(); stage != libwallet.TradingStageRestoring || len(got) != 2 {
		t.Errorf("after restoring: stage %q, syncs %v, want restoring with the two syncs", stage, got)
	}
}

// TestTurnOnPerNetwork checks a running turn-on shows only on the manager it
// runs on: a network switched to since has its own.
func TestTurnOnPerNetwork(t *testing.T) {
	old, switched := new(libwallet.AssetsManager), new(libwallet.AssetsManager)
	if startTurnOn(old, 1) == nil || startTurnOn(old, 2) != nil {
		t.Fatal("a second turn-on on the same network was not refused")
	}
	defer endTurnOn(old)
	if got := turningOnID(switched); got != -1 {
		t.Errorf("switched network: turning on %d, want none", got)
	}
	if startTurnOn(switched, 1) == nil {
		t.Error("switched network: turn-on refused while the old network's runs")
	}
	endTurnOn(switched)
	if got := turningOnID(old); got != 1 {
		t.Errorf("old network after the switched one's end: turning on %d, want 1", got)
	}
	if TradingGroupShown(old, 1) || !TradingGroupShown(switched, 1) {
		t.Errorf("group shown on the turning-on network %v, on the other %v; want hidden, shown", TradingGroupShown(old, 1), TradingGroupShown(switched, 1))
	}
	endTurnOn(old)
	if got := turningOnID(old); got != -1 {
		t.Errorf("after its end: turning on %d, want none", got)
	}
}

// TestTradingConfirmKeys checks the confirm of a delete, reset or switch takes
// Escape but not Return or Enter: the window hands a modal only the keys its
// KeysToHandle lists, so a reflex Return does not press the delete button.
func TestTradingConfirmKeys(t *testing.T) {
	l := &load.Load{AppInfo: &load.AppInfo{}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
	confirmed := false
	confirm := newTradingConfirm(l, "Reset trading data", "body", "Reset", func(*modal.InfoModal) bool { confirmed = true; return true })
	if confirmed {
		t.Error("the confirm ran its action before a click")
	}
	m, ok := confirm.(load.KeyEventHandler)
	if !ok {
		t.Fatal("the confirm handles no keys")
	}
	var names []key.Name
	for _, f := range m.KeysToHandle() {
		if kf, ok := f.(key.Filter); ok {
			names = append(names, kf.Name)
		}
	}
	if fmt.Sprint(names) != fmt.Sprint([]key.Name{key.NameEscape}) {
		t.Errorf("confirm handles keys %v, want only Escape", names)
	}
}

// TestListedRefusal checks which refusals get their own dialog: a blocked
// reset, a turn-on running and trading not running; a wrong password stays
// under the field, where retyping helps.
func TestListedRefusal(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("x: %w", &libwallet.TradingResetBlockedError{Match: true}), true},
		{fmt.Errorf("x: %w", libwallet.ErrTradingTurningOn), true},
		{fmt.Errorf("x: %w", libwallet.ErrTradingNotRunning), true},
		{fmt.Errorf("invalid passphrase"), false},
	} {
		if got := listedRefusal(c.err); got != c.want {
			t.Errorf("listedRefusal(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// TestTurnOnPassErrors: a wrong spending passphrase or startup password is
// named under its own field; any other failure stays the dialog's error.
func TestTurnOnPassErrors(t *testing.T) {
	wrong := errors.New(utils.ErrInvalidPassphrase)
	other := errors.New("disk full")
	for _, c := range []struct {
		name              string
		spending, startup error
		want              turnOnErr
	}{
		{"both right", nil, nil, turnOnErr{}},
		{"wrong spending", wrong, nil, turnOnErr{spending: values.String(values.StrTradingSpendingInvalid)}},
		{"wrong startup", nil, wrong, turnOnErr{startup: values.String(values.StrTradingStartupInvalid)}},
		{"both wrong: spending first", wrong, wrong, turnOnErr{spending: values.String(values.StrTradingSpendingInvalid)}},
		{"spending check failed otherwise", other, nil, turnOnErr{other: "disk full"}},
		{"startup check failed otherwise", nil, other, turnOnErr{other: "disk full"}},
	} {
		got := checkTurnOnPasses("s", "u",
			func(p string) error {
				if p != "s" {
					t.Errorf("%s: the spending check got %q, want the spending passphrase", c.name, p)
				}
				return c.spending
			}, func(p string) error {
				if p != "u" {
					t.Errorf("%s: the startup check got %q, want the startup password", c.name, p)
				}
				return c.startup
			})
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestRemoveIfNamed: the unopened trading wallet is removed as any wallet
// is, by typing its name: another name removes nothing; a failed removal is
// shown, not taken for done.
func TestRemoveIfNamed(t *testing.T) {
	calls := 0
	remove := func() error { calls++; return nil }
	if errText, removed := removeIfNamed("B", "w", remove); removed || calls != 0 || errText != values.String(values.StrWalletNameMismatch) {
		t.Errorf("another name: removed %v, calls %d, error %q", removed, calls, errText)
	}
	if errText, removed := removeIfNamed("w", "w", remove); !removed || calls != 1 || errText != "" {
		t.Errorf("its name: removed %v, calls %d, error %q", removed, calls, errText)
	}
	failing := func() error { return errors.New("db closed") }
	if errText, removed := removeIfNamed("w", "w", failing); removed || errText != values.TranslateErr("db closed") {
		t.Errorf("failed removal: removed %v, error %q", removed, errText)
	}
}

// TestResetStartupCheck: the reset, switch and trading wallet's delete verify
// the startup password before the reset's check, which refuses some states
// before reading it; a wrong one is named under the field and nothing is checked.
func TestResetStartupCheck(t *testing.T) {
	given := func(what, p string) {
		if p != "x" {
			t.Errorf("%s got %q, want the startup password typed", what, p)
		}
	}
	wrong := func(p string) error { given("verify", p); return errors.New(utils.ErrInvalidPassphrase) }
	right := func(p string) error { given("verify", p); return nil }
	checked := false
	dust := []libwallet.TradingCoin{{Symbol: "BTC"}}
	check := func(p string) ([]libwallet.TradingCoin, error) {
		given("the reset's check", p)
		checked = true
		return dust, libwallet.ErrTradingNotRunning
	}
	_, field, err := checkResetStartup("x", wrong, check)
	if field != values.String(values.StrTradingStartupInvalid) || err != nil || checked {
		t.Errorf("wrong password: field %q, err %v, checked %v; want the startup field's error and no check", field, err, checked)
	}
	// Not the field's: the dialog shows it above the fields.
	_, field, err = checkResetStartup("x", func(string) error { return errors.New("db closed") }, check)
	if field != "" || err == nil || err.Error() != values.TranslateErr("db closed") || checked {
		t.Errorf("verify failing otherwise: field %q, err %v, checked %v; want the error, not the field's", field, err, checked)
	}
	gotDust, field, err := checkResetStartup("x", right, check)
	if field != "" || !errors.Is(err, libwallet.ErrTradingNotRunning) || !checked {
		t.Errorf("right password: field %q, err %v, checked %v; want the check's refusal", field, err, checked)
	}
	if fmt.Sprint(gotDust) != fmt.Sprint(dust) {
		t.Errorf("right password: dust %v, want the check's %v (the confirm's dust lines)", gotDust, dust)
	}
}

// TestRemovableUnopened: the refusal offers the unopened trading wallet's
// removal only when its seed was backed up or it was restored from one: the
// removal deletes the stored seed, the only copy of one never backed up.
func TestRemovableUnopened(t *testing.T) {
	bad := map[int]*sharedW.Wallet{
		1: {IsBackedUp: true},
		2: {IsRestored: true},
		3: {},
	}
	for id, want := range map[int]bool{1: true, 2: true, 3: false, 4: false} {
		if got := removableUnopened(bad, id); got != want {
			t.Errorf("wallet %d: removable %v, want %v", id, got, want)
		}
	}
	// The Trading pages offer the same removal.
	bad[1].Name = "trading"
	for id, want := range map[int]bool{1: true, 2: true, 3: false, 4: false} {
		got, name, ok := unopenedTrading(bad, id)
		if ok != want || (ok && (got != id || name != bad[id].Name)) || (!ok && got != -1) {
			t.Errorf("wallet %d on a Trading page: %d %q %v, want removable %v", id, got, name, ok, want)
		}
	}
}
