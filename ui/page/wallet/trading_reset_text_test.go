package wallet

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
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
