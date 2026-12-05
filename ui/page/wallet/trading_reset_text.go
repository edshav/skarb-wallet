package wallet

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// tradingResetText is the text for a refused reset of the trading data, or a
// refused delete of the trading wallet: each blocker with its way out.
func tradingResetText(err error) string {
	var blocked *libwallet.TradingResetBlockedError
	switch {
	case errors.As(err, &blocked):
	case errors.Is(err, libwallet.ErrTradingTurningOn):
		return values.String(values.StrTradingResetWait)
	case errors.Is(err, libwallet.ErrTradingNotRunning):
		return values.String(values.StrTradingResetNotRunning)
	default:
		return values.TranslateErr(err.Error())
	}
	lines := []string{values.String(values.StrTradingResetBlocked)}
	if blocked.Match {
		lines = append(lines, values.String(values.StrTradingResetActive))
	}
	if blocked.Booked {
		lines = append(lines, values.String(values.StrTradingResetBooked))
	}
	if len(blocked.Bonds) > 0 {
		last := blocked.Bonds[0].RefundAfter
		for _, b := range blocked.Bonds[1:] {
			if b.RefundAfter.After(last) {
				last = b.RefundAfter
			}
		}
		date := last.Local().Format(time.DateTime)
		// Renewal unknown without the server's config: turning it off is
		// still named.
		switch {
		case blocked.Disabled:
			lines = append(lines, values.StringF(values.StrTradingResetBondDisabled, date))
		case blocked.Renewal || blocked.ServerUnreached:
			lines = append(lines, values.StringF(values.StrTradingResetBond, date))
		default:
			lines = append(lines, values.StringF(values.StrTradingResetBondOff, date))
		}
		if blocked.ServerUnreached {
			lines = append(lines, values.StringF(values.StrTradingResetServer, date))
		}
	}
	// The bond line names turning renewal off, unless it is a disabled
	// account's.
	if blocked.Renewal && (len(blocked.Bonds) == 0 || blocked.Disabled) {
		lines = append(lines, values.String(values.StrTradingResetRenewal))
	}
	for _, b := range blocked.Balances {
		key := values.StrTradingResetBalance
		// "An" before a symbol whose first letter is read with a vowel: LTC.
		if strings.ContainsRune("AEFHILMNORSX", rune(b.Symbol[0])) {
			key = values.StrTradingResetBalanceAn
		}
		lines = append(lines, values.StringF(key, b.Symbol, tradingAmount(b)))
	}
	for _, sym := range blocked.NotOpened {
		lines = append(lines, values.StringF(values.StrTradingResetNotOpened, sym))
	}
	return strings.Join(lines, "\n")
}

// tradingResetConfirmText is the confirm of a reset, or of the trading
// wallet's delete, with a line for each remainder too small to send.
func tradingResetConfirmText(dust []libwallet.TradingCoin) string {
	lines := []string{values.String(values.StrTradingResetConfirm)}
	for _, d := range dust {
		if d.Unread {
			lines = append(lines, values.StringF(values.StrTradingResetUnread, d.Symbol))
			continue
		}
		lines = append(lines, values.StringF(values.StrTradingResetDust, tradingAmount(d)))
	}
	return strings.Join(lines, "\n")
}

// tradingAmount formats a BTC or LTC amount: 8 decimals each.
func tradingAmount(c libwallet.TradingCoin) string {
	s := strings.TrimRight(fmt.Sprintf("%d.%08d", c.Atoms/1e8, c.Atoms%1e8), "0")
	return strings.TrimSuffix(s, ".") + " " + c.Symbol
}
