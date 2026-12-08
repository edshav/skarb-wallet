package components

import (
	"strconv"
	"strings"

	"gioui.org/io/event"
	"gioui.org/io/key"

	"github.com/monetarium/monetarium-node/dcrutil"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// SwapWarning is the step that would leave the DEX's active matches waiting,
// or, for WarnSyncOffAtStart, the state that already does.
type SwapWarning int

const (
	WarnQuit SwapWarning = iota
	WarnSyncOff
	WarnNetworkSwitch
	WarnSyncOffAtStart
)

// swapWarnButtons are each step's "keep" and "go ahead" buttons.
var swapWarnButtons = map[SwapWarning][2]string{
	WarnQuit:           {values.StrSwapWarnKeepRunning, values.StrSwapWarnQuit},
	WarnSyncOff:        {values.StrSwapWarnKeepSync, values.StrSwapWarnSyncOff},
	WarnNetworkSwitch:  {values.StrSwapWarnKeepNetwork, values.StrSwapWarnSwitch},
	WarnSyncOffAtStart: {values.StrSwapWarnKeepSyncOff, values.StrSwapWarnSyncOn},
}

// ShowSwapWarning shows the warning when the DEX client has an active match,
// and returns it; proceed runs once the user confirms. With no active match it
// shows nothing, returns nil and leaves proceed to the caller. newNet is the
// network a switch goes to.
func ShowSwapWarning(l *load.Load, nav app.WindowNavigator, kind SwapWarning, newNet libutils.NetworkType, proceed func()) app.Modal {
	matches := l.AssetsManager.ActiveMatches()
	if len(matches) == 0 {
		return nil
	}
	buttons := swapWarnButtons[kind]
	m := swapWarningModal{modal.NewCustomModal(l).
		Title(values.String(values.StrSwapWarnTitle)).
		Body(swapWarningText(matches, kind, l.AssetsManager.NetType().Display(), newNet.Display())).
		SetCancelable(true).
		SetNegativeButtonText(values.String(buttons[0])).
		SetPositiveButtonText(values.String(buttons[1])).
		SetPositiveButtonCallback(func(_ bool, _ *modal.InfoModal) bool {
			proceed()
			return true
		})}
	nav.ShowModal(m)
	return m
}

// swapWarningModal leaves Return and Enter alone: on a window opened again for
// the warning, a reflex Return must not quit. Escape keeps the step undone.
type swapWarningModal struct{ *modal.InfoModal }

func (swapWarningModal) KeysToHandle() []event.Filter {
	return []event.Filter{key.Filter{Name: key.NameEscape}}
}

// swapWarningText is the warning's body: first the network line for a switch
// or the sync line at a start with sync off; then a row per match with its
// redeem deadline; then the strike line while a match waits on the user's own
// swap or redeem.
func swapWarningText(matches []libwallet.ActiveMatch, kind SwapWarning, curNet, newNet string) string {
	var paras []string
	switch kind {
	case WarnNetworkSwitch:
		paras = append(paras, values.StringF(values.StrSwapWarnNetwork, curNet, newNet))
	case WarnSyncOffAtStart:
		paras = append(paras, values.String(values.StrSwapWarnSyncIsOff))
	}
	due := false
	for _, m := range matches {
		// shortcut: 8 decimals, as VAR, BTC and LTC, Skarb's only DEX coins; a base
		// coin of another scale needs asset.UnitInfo in activeMatchRows.
		qty := strconv.FormatFloat(dcrutil.Amount(m.Qty).ToCoin(), 'f', -1, 64)
		paras = append(paras, values.StringF(values.StrSwapWarnRow, orderTypeLabel(m), m.Base, m.Quote, qty, m.Base)+
			"\n"+values.StringF(values.StrSwapWarnRedeemBy, m.RedeemBy.Local().Format("2006-01-02 15:04")))
		due = due || m.OwnStepDue
	}
	if due {
		strike := values.StrSwapWarnStrike
		if kind == WarnSyncOffAtStart {
			strike = values.StrSwapWarnStrikeSyncOff
		}
		paras = append(paras, values.String(strike))
	}
	return strings.Join(paras, "\n\n")
}

func orderTypeLabel(m libwallet.ActiveMatch) string {
	switch {
	case m.Limit && m.Sell:
		return values.String(values.StrSwapWarnLimitSell)
	case m.Limit:
		return values.String(values.StrSwapWarnLimitBuy)
	case m.Sell:
		return values.String(values.StrSwapWarnMarketSell)
	}
	return values.String(values.StrSwapWarnMarketBuy)
}
