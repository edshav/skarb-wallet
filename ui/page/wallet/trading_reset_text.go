package wallet

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// tradingLine is a line of a refused delete, reset or switch: a blocker with
// its way out, and the screen that holds it, if any.
type tradingLine struct {
	text, screen string
}

// tradingResetText is the text for a refused reset of the trading data, or a
// refused delete of the trading wallet: each blocker with its way out.
func tradingResetText(err error) string {
	var texts []string
	for _, l := range tradingResetLines(err, true) {
		texts = append(texts, l.text)
	}
	return strings.Join(texts, "\n")
}

// tradingResetLines is the refusal of a delete, reset or switch: for a
// blocked one, a heading, then a line per blocker naming its screen. on is
// whether trading is on: with it off, no screen disables the VARDEX account,
// so the server line, which offers that, is left out.
func tradingResetLines(err error, on bool) []tradingLine {
	var blocked *libwallet.TradingResetBlockedError
	switch {
	case errors.As(err, &blocked):
	case errors.Is(err, libwallet.ErrTradingTurningOn):
		return []tradingLine{{text: values.String(values.StrTradingResetWait)}}
	case errors.Is(err, libwallet.ErrTradingNotRunning):
		return []tradingLine{{text: values.String(values.StrTradingResetNotRunning)}}
	default:
		return []tradingLine{{text: values.TranslateErr(err.Error())}}
	}
	orders, bond := values.String(values.StrOrders), values.String(values.StrBond)
	lines := []tradingLine{{text: values.String(values.StrTradingResetBlocked)}}
	if blocked.Match {
		lines = append(lines, tradingLine{values.String(values.StrTradingResetActive), orders})
	}
	if blocked.Booked {
		lines = append(lines, tradingLine{values.String(values.StrTradingResetBooked), orders})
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
			lines = append(lines, tradingLine{values.StringF(values.StrTradingResetBondDisabled, date), bond})
		case blocked.Renewal || blocked.ServerUnreached:
			lines = append(lines, tradingLine{values.StringF(values.StrTradingResetBond, date), bond})
		default:
			lines = append(lines, tradingLine{values.StringF(values.StrTradingResetBondOff, date), bond})
		}
		if blocked.ServerUnreached && on {
			lines = append(lines, tradingLine{values.StringF(values.StrTradingResetServer, date), bond})
		}
	}
	// The bond line names turning renewal off, unless it is a disabled
	// account's.
	if blocked.Renewal && (len(blocked.Bonds) == 0 || blocked.Disabled) {
		lines = append(lines, tradingLine{values.String(values.StrTradingResetRenewal), bond})
	}
	for _, b := range blocked.Balances {
		key := values.StrTradingResetBalance
		// "An" before a symbol whose first letter is read with a vowel: LTC.
		if strings.ContainsRune("AEFHILMNORSX", rune(b.Symbol[0])) {
			key = values.StrTradingResetBalanceAn
		}
		lines = append(lines, tradingLine{values.StringF(key, b.Symbol, tradingAmount(b)), b.Symbol})
	}
	for _, sym := range blocked.NotOpened {
		lines = append(lines, tradingLine{text: values.StringF(values.StrTradingResetNotOpened, sym)})
	}
	if blocked.Syncing {
		lines = append(lines, tradingLine{text: values.String(values.StrTradingResetSyncing)})
	}
	return lines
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

// tradingAmount formats a BTC or LTC amount.
func tradingAmount(c libwallet.TradingCoin) string { return CoinAmount(c.Atoms, c.Symbol) }

// CoinAmount shows atoms of a VAR, BTC or LTC amount, 8 decimals each, with its
// symbol and no trailing zeros, and a decimal comma in Ukrainian.
func CoinAmount(atoms uint64, symbol string) string {
	s := strings.TrimRight(fmt.Sprintf("%d.%08d", atoms/1e8, atoms%1e8), "0")
	s = strings.TrimSuffix(s, ".")
	if values.UserLanguages[0] == localizable.UKRAINIAN {
		s = strings.Replace(s, ".", ",", 1)
	}
	return s + " " + symbol
}
