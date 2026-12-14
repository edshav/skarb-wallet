package wallet

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// TestTradingResetText checks the refusal of a reset names each blocker and
// its way out, the last bond's refund date, and the wait and not-running
// lines; and the confirm names each remainder too small to send.
func TestTradingResetText(t *testing.T) {
	first := time.Date(2027, 1, 2, 3, 4, 0, 0, time.UTC)
	last := first.Add(48 * time.Hour)
	lastDate := last.Local().Format(time.DateTime)
	for _, c := range []struct {
		name string
		err  error
		want []string
		not  []string
	}{
		{"wait", fmt.Errorf("x: %w", libwallet.ErrTradingTurningOn), []string{values.String(values.StrTradingResetWait)}, nil},
		{"not running", libwallet.ErrTradingNotRunning, []string{values.String(values.StrTradingResetNotRunning)}, nil},
		{"other", errors.New(utils.ErrInvalidPassphrase), []string{values.String(values.StrInvalidPassphrase)}, []string{utils.ErrInvalidPassphrase}},
		{"match", &libwallet.TradingResetBlockedError{Match: true},
			[]string{values.String(values.StrTradingResetBlocked), values.String(values.StrTradingResetActive)},
			[]string{lastDate, values.String(values.StrTradingResetBooked)}},
		{"booked", &libwallet.TradingResetBlockedError{Booked: true},
			[]string{values.String(values.StrTradingResetBlocked), values.String(values.StrTradingResetBooked)},
			[]string{values.String(values.StrTradingResetActive)}},
		{"bonds, renewal on", &libwallet.TradingResetBlockedError{Renewal: true, Bonds: []libwallet.TradingBond{
			{Symbol: "BTC", Atoms: 1e5, RefundAfter: first}, {Symbol: "VAR", Atoms: 1e8, RefundAfter: last}}},
			[]string{values.StringF(values.StrTradingResetBond, lastDate)},
			[]string{values.String(values.StrTradingResetActive), values.String(values.StrTradingResetBooked), values.StringF(values.StrTradingResetServer, lastDate),
				values.String(values.StrTradingResetRenewal), values.StringF(values.StrTradingResetBondOff, lastDate)}},
		{"bonds, server not reached", &libwallet.TradingResetBlockedError{ServerUnreached: true, Bonds: []libwallet.TradingBond{
			{Symbol: "VAR", Atoms: 1e8, RefundAfter: last}}},
			[]string{values.StringF(values.StrTradingResetBond, lastDate), values.StringF(values.StrTradingResetServer, lastDate)},
			[]string{values.StringF(values.StrTradingResetBondOff, lastDate)}},
		{"bonds, renewal off", &libwallet.TradingResetBlockedError{Bonds: []libwallet.TradingBond{
			{Symbol: "LTC", Atoms: 1e6, RefundAfter: first}, {Symbol: "LTC", Atoms: 1e6, RefundAfter: last}}},
			[]string{values.StringF(values.StrTradingResetBondOff, lastDate)},
			[]string{values.StringF(values.StrTradingResetBond, lastDate), values.String(values.StrTradingResetRenewal), values.StringF(values.StrTradingResetServer, lastDate)}},
		{"bonds, account disabled", &libwallet.TradingResetBlockedError{Disabled: true, Bonds: []libwallet.TradingBond{
			{Symbol: "VAR", Atoms: 1e8, RefundAfter: first}, {Symbol: "VAR", Atoms: 1e8, RefundAfter: last}}},
			[]string{values.StringF(values.StrTradingResetBondDisabled, lastDate)},
			[]string{values.StringF(values.StrTradingResetBond, lastDate), values.StringF(values.StrTradingResetBondOff, lastDate), values.String(values.StrTradingResetRenewal)}},
		{"bonds of a disabled account, renewal on for another", &libwallet.TradingResetBlockedError{Disabled: true, Renewal: true, Bonds: []libwallet.TradingBond{
			{Symbol: "VAR", Atoms: 1e8, RefundAfter: last}}},
			[]string{values.StringF(values.StrTradingResetBondDisabled, lastDate), values.String(values.StrTradingResetRenewal)},
			[]string{values.StringF(values.StrTradingResetBond, lastDate)}},
		{"one bond, renewal on", &libwallet.TradingResetBlockedError{Renewal: true, Bonds: []libwallet.TradingBond{
			{Symbol: "VAR", Atoms: 1e8, RefundAfter: last}}},
			[]string{values.StringF(values.StrTradingResetBond, lastDate)},
			[]string{values.String(values.StrTradingResetRenewal)}},
		{"renewal on, no bond", &libwallet.TradingResetBlockedError{Renewal: true},
			[]string{values.String(values.StrTradingResetBlocked), values.String(values.StrTradingResetRenewal)},
			[]string{lastDate}},
		{"not opened", &libwallet.TradingResetBlockedError{NotOpened: []string{"LTC"}},
			[]string{values.StringF(values.StrTradingResetNotOpened, "LTC")}, nil},
		{"balances", &libwallet.TradingResetBlockedError{Balances: []libwallet.TradingCoin{
			{Symbol: "BTC", Atoms: 12345678}, {Symbol: "LTC", Atoms: 200000000}}},
			[]string{values.StringF(values.StrTradingResetBalance, "BTC", "0.12345678 BTC"),
				values.StringF(values.StrTradingResetBalanceAn, "LTC", "2 LTC")}, []string{"A LTC"}},
	} {
		got := tradingResetText(c.err)
		for _, w := range c.want {
			if w == "" || !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", c.name, got, w)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q has %q", c.name, got, n)
			}
		}
	}

	got := tradingResetConfirmText([]libwallet.TradingCoin{{Symbol: "LTC", Atoms: 500}})
	for _, w := range []string{values.String(values.StrTradingResetConfirm), values.StringF(values.StrTradingResetDust, "0.000005 LTC")} {
		if !strings.Contains(got, w) {
			t.Errorf("confirm %q lacks %q", got, w)
		}
	}
	got = tradingResetConfirmText([]libwallet.TradingCoin{{Symbol: "BTC", Unread: true}})
	if w := values.StringF(values.StrTradingResetUnread, "BTC"); !strings.Contains(got, w) || strings.Contains(got, values.StringF(values.StrTradingResetDust, "0 BTC")) {
		t.Errorf("confirm %q, want %q and no dust line", got, w)
	}
	if got := tradingResetConfirmText(nil); got != values.String(values.StrTradingResetConfirm) {
		t.Errorf("confirm with no dust %q", got)
	}
}

// TestBlockerLines checks the refusal of a delete, reset or switch: one line
// per blocker, each naming its way out and the screen that holds it, the
// bond line its refund date; the confirm's lines with no blocker; and the
// wait line while trading is turning on.
func TestBlockerLines(t *testing.T) {
	locked := time.Date(2027, 1, 2, 3, 4, 0, 0, time.UTC)
	unconfirmed := locked.Add(48 * time.Hour) // a bond broadcast, not yet confirmed
	date := unconfirmed.Local().Format(time.DateTime)
	got := tradingResetLines(&libwallet.TradingResetBlockedError{
		Match:    true,
		Renewal:  true,
		Bonds:    []libwallet.TradingBond{{Symbol: "VAR", Atoms: 1e8, RefundAfter: locked}, {Symbol: "VAR", Atoms: 1e8, RefundAfter: unconfirmed}},
		Balances: []libwallet.TradingCoin{{Symbol: "BTC", Atoms: 12345678}},
	}, true)
	want := []tradingLine{
		{text: values.String(values.StrTradingResetBlocked)},
		{values.String(values.StrTradingResetActive), values.String(values.StrOrders)},
		{values.StringF(values.StrTradingResetBond, date), values.String(values.StrBond)},
		{values.StringF(values.StrTradingResetBalance, "BTC", "0.12345678 BTC"), "BTC"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("blocked lines\n got %q\nwant %q", got, want)
	}

	screens := map[string]*libwallet.TradingResetBlockedError{
		values.String(values.StrOrders): {Booked: true},
		values.String(values.StrBond):   {Renewal: true},
		"LTC":                           {Balances: []libwallet.TradingCoin{{Symbol: "LTC", Atoms: 1}}},
	}
	for screen, blocked := range screens {
		if lines := tradingResetLines(blocked, true); len(lines) != 2 || lines[1].screen != screen {
			t.Errorf("%v: lines %q, want one blocker on %s", blocked, lines, screen)
		}
	}
	server := tradingResetLines(&libwallet.TradingResetBlockedError{ServerUnreached: true, Bonds: []libwallet.TradingBond{{Symbol: "VAR", RefundAfter: locked}}}, true)
	if len(server) != 3 || server[1].screen != values.String(values.StrBond) || server[2].screen != values.String(values.StrBond) {
		t.Errorf("server not reached: lines %q, want the bond and server lines on Bond", server)
	}
	// With trading off no screen disables the VARDEX account: the server
	// line, which offers it, goes; the bond line stays as with trading on.
	serverOff := tradingResetLines(&libwallet.TradingResetBlockedError{ServerUnreached: true, Bonds: []libwallet.TradingBond{{Symbol: "VAR", RefundAfter: locked}}}, false)
	if fmt.Sprint(serverOff) != fmt.Sprint(server[:2]) {
		t.Errorf("server not reached, trading off:\n got %q\nwant %q", serverOff, server[:2])
	}
	if got := tradingRefusalLines(&libwallet.TradingResetBlockedError{ServerUnreached: true, Bonds: []libwallet.TradingBond{{Symbol: "VAR", RefundAfter: locked}}}, false, false, false, true); fmt.Sprint(got) != fmt.Sprint(server[:2]) {
		t.Errorf("refusal, server not reached, trading off:\n got %q\nwant %q", got, server[:2])
	}
	if got := tradingRefusalLines(&libwallet.TradingResetBlockedError{ServerUnreached: true, Bonds: []libwallet.TradingBond{{Symbol: "VAR", RefundAfter: locked}}}, false, true, false, true); fmt.Sprint(got) != fmt.Sprint(server) {
		t.Errorf("refusal, server not reached, trading on:\n got %q\nwant %q", got, server)
	}
	if lines := tradingResetLines(&libwallet.TradingResetBlockedError{Disabled: true, Bonds: []libwallet.TradingBond{{Symbol: "VAR", RefundAfter: locked}}}, true); len(lines) != 2 || lines[1].screen != values.String(values.StrBond) {
		t.Errorf("disabled account: lines %q, want its bond line on Bond", lines)
	}
	if lines := tradingResetLines(&libwallet.TradingResetBlockedError{NotOpened: []string{"BTC"}}, true); len(lines) != 2 || lines[1].screen != "" {
		t.Errorf("not opened: lines %q, want one line with no screen (a restart)", lines)
	}

	if got := tradingResetConfirmText(nil); got != values.String(values.StrTradingResetConfirm) {
		t.Errorf("confirm with no blocker %q, want only the trading-data line", got)
	}
	dust := values.StringF(values.StrTradingResetDust, "0.000005 BTC")
	if got := tradingResetConfirmText([]libwallet.TradingCoin{{Symbol: "BTC", Atoms: 500}}); got != values.String(values.StrTradingResetConfirm)+"\n"+dust {
		t.Errorf("confirm with BTC dust %q, want the trading-data and dust lines", got)
	}

	// With trading off, an unsynced BTC or LTC wallet is the syncing line, among
	// the other blockers, with no screen.
	got = tradingResetLines(&libwallet.TradingResetBlockedError{
		Booked:  true,
		Syncing: true,
		Bonds:   []libwallet.TradingBond{{Symbol: "VAR", Atoms: 1e8, RefundAfter: locked}},
	}, false)
	want = []tradingLine{
		{text: values.String(values.StrTradingResetBlocked)},
		{values.String(values.StrTradingResetBooked), values.String(values.StrOrders)},
		{values.StringF(values.StrTradingResetBondOff, locked.Local().Format(time.DateTime)), values.String(values.StrBond)},
		{text: values.String(values.StrTradingResetSyncing)},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("blocked with a wallet syncing\n got %q\nwant %q", got, want)
	}

	// Removing, resetting and switching all show their refusal through
	// tradingResetLines.
	wait := []tradingLine{{text: values.String(values.StrTradingResetWait)}}
	if got := tradingResetLines(fmt.Errorf("x: %w", libwallet.ErrTradingTurningOn), true); fmt.Sprint(got) != fmt.Sprint(wait) {
		t.Errorf("turning on: lines %q, want the wait line", got)
	}
	// With no turn-on from Settings running, the check's wait is shown as the
	// syncing line, whatever trading's state: with trading on it is a BTC or
	// LTC wallet's sync.
	syncing := []tradingLine{{text: values.String(values.StrTradingResetSyncing)}}
	for _, on := range []bool{true, false} {
		if got := tradingRefusalLines(libwallet.ErrTradingTurningOn, false, on, false, false); fmt.Sprint(got) != fmt.Sprint(syncing) {
			t.Errorf("no turn-on running, trading on %v: lines %q, want the syncing line", on, got)
		}
		if got := tradingRefusalLines(libwallet.ErrTradingTurningOn, false, on, false, true); fmt.Sprint(got) != fmt.Sprint(wait) {
			t.Errorf("a turn-on running, trading on %v: lines %q, want the wait line", on, got)
		}
	}
	notRunning := tradingResetLines(libwallet.ErrTradingNotRunning, true)
	if got := tradingRefusalLines(libwallet.ErrTradingNotRunning, false, true, false, false); fmt.Sprint(got) != fmt.Sprint(notRunning) {
		t.Errorf("another refusal, no turn-on running: lines %q, want its own %q", got, notRunning)
	}
}

// TestRestoreLine checks that after the trading wallet was deleted, as it
// failed to load, the "already set up" refusal and every listed reset
// refusal name its restore from its seed; otherwise neither does.
func TestRestoreLine(t *testing.T) {
	restore := values.String(values.StrTradingRestoreWallet)
	refusals := []error{
		&libwallet.TradingResetBlockedError{Bonds: []libwallet.TradingBond{{Symbol: "VAR", RefundAfter: time.Now()}}},
		libwallet.ErrTradingTurningOn,
	}
	for _, deleted := range []bool{true, false} {
		if got := strings.Contains(tradingSetUpText(deleted), restore); got != deleted {
			t.Errorf("set-up refusal, deleted %v: restore line %v", deleted, got)
		}
		if !strings.HasPrefix(tradingSetUpText(deleted), values.String(values.StrTradingSetUp)) {
			t.Errorf("set-up refusal, deleted %v: %q lacks the set-up line", deleted, tradingSetUpText(deleted))
		}
		for _, err := range refusals {
			lines := tradingRefusalLines(err, deleted, !deleted, false, true)
			if got := lines[len(lines)-1].text == restore; got != deleted {
				t.Errorf("reset refusal %v, deleted %v: restore line last %v", err, deleted, got)
			}
		}
		{
			// No turn-on from Settings running: the syncing line, then the
			// restore line after the delete.
			want := []string{values.String(values.StrTradingResetSyncing)}
			if deleted {
				want = append(want, restore)
			}
			var got []string
			for _, l := range tradingRefusalLines(libwallet.ErrTradingTurningOn, deleted, !deleted, false, false) {
				got = append(got, l.text)
			}
			if !slices.Equal(got, want) {
				t.Errorf("no turn-on running, deleted %v: lines %q, want %q", deleted, got, want)
			}
		}

		// With trading off after the delete, core holds no VAR wallet: a
		// restart does not open it; restoring it and turning trading on does. BTC's stays.
		lines := tradingRefusalLines(&libwallet.TradingResetBlockedError{NotOpened: []string{"VAR", "BTC"}}, deleted, !deleted, false, true)
		var got []string
		for _, l := range lines {
			got = append(got, l.text)
		}
		var want []string
		want = append(want, values.String(values.StrTradingResetBlocked))
		if !deleted {
			want = append(want, values.StringF(values.StrTradingResetNotOpened, "VAR"))
		}
		want = append(want, values.StringF(values.StrTradingResetNotOpened, "BTC"))
		if deleted {
			want = append(want, restore)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("VAR and BTC not opened, deleted %v:\n got %q\nwant %q", deleted, got, want)
		}
	}
}

// TestUnopenedTradingWallet: with trading on and not running because its
// wallet failed to open, a restart opens nothing, so the refusal names the
// wallet's way out in place of the restart line; any other start that went
// on without trading keeps the restart line.
func TestUnopenedTradingWallet(t *testing.T) {
	text := func(lines []tradingLine) string {
		var s []string
		for _, l := range lines {
			s = append(s, l.text)
		}
		return strings.Join(s, " | ")
	}
	unopened := values.String(values.StrTradingWalletNotOpened)
	restart := values.String(values.StrTradingResetNotRunning)
	if got := text(tradingRefusalLines(libwallet.ErrTradingNotRunning, false, true, true, true)); got != unopened {
		t.Errorf("not running, trading wallet not opened: %q, want %q", got, unopened)
	}
	if got := text(tradingRefusalLines(libwallet.ErrTradingNotRunning, false, true, false, true)); got != restart {
		t.Errorf("not running, trading wallet opened: %q, want %q", got, restart)
	}
	// Other refusals are not touched by the unopened wallet.
	if got := text(tradingRefusalLines(libwallet.ErrTradingTurningOn, false, true, true, true)); got != values.String(values.StrTradingResetWait) {
		t.Errorf("turning on, trading wallet not opened: %q", got)
	}
}

// TestTradingAmountUK: the refusal's and the confirm's amounts take the
// decimal comma in Ukrainian, as the BTC and LTC pages do.
func TestTradingAmountUK(t *testing.T) {
	defer values.SetUserLanguage(values.DefaultLanguage)
	values.SetUserLanguage(localizable.UKRAINIAN)
	if got := tradingAmount(libwallet.TradingCoin{Symbol: "BTC", Atoms: 2_500_000}); got != "0,025 BTC" {
		t.Errorf("uk: %q, want \"0,025 BTC\"", got)
	}
}
