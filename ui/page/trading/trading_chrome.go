// Package trading holds the pages of the sidebar's Trading group.
package trading

import (
	"gioui.org/layout"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	walletpage "github.com/monetarium/skarb-wallet/ui/page/wallet"
	"github.com/monetarium/skarb-wallet/ui/values"
)

type (
	C = layout.Context
	D = layout.Dimensions
)

// chrome is what each page of the Trading group shows around its content: the
// keep-awake banner while a match is active and the system refused it, and,
// with trading not running, the line saying so in place of the content.
type chrome struct {
	*load.Load
	remove cryptomaterial.Button
}

func newChrome(l *load.Load) *chrome {
	return &chrome{Load: l, remove: l.Theme.OutlineButton(values.String(values.StrRemoveWallet))}
}

// layout draws the page: running reports whether trading runs, read off the
// frame by the page; content draws the page's own part.
func (ch *chrome) layout(gtx C, win app.WindowNavigator, running bool, content layout.Widget) D {
	var id int
	var name string
	var unopened bool
	if !running {
		id, name, unopened = walletpage.UnopenedTradingWallet(ch.AssetsManager)
	}
	if unopened && ch.remove.Clicked(gtx) {
		win.ShowModal(walletpage.RemoveUnopenedTradingWallet(ch.Load, win, id, name))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			if !ch.Device.IdleSleepFailed() {
				return D{}
			}
			banner := ch.Theme.Body2(values.String(values.StrCannotKeepAwake))
			banner.Color = ch.Theme.Color.Danger
			return layout.Inset{Bottom: values.MarginPadding16}.Layout(gtx, banner.Layout)
		}),
		layout.Flexed(1, func(gtx C) D {
			if running {
				return content(gtx)
			}
			// With the trading wallet not opened, a restart does not start
			// trading: its line offers the wallet's removal.
			text := values.StrTradingNotRunningPage
			if unopened {
				text = values.StrTradingWalletNotOpened
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(ch.Theme.Body1(values.String(text)).Layout),
				layout.Rigid(func(gtx C) D {
					if !unopened {
						return D{}
					}
					return layout.Inset{Top: values.MarginPadding16}.Layout(gtx, ch.remove.Layout)
				}),
			)
		}),
	)
}
