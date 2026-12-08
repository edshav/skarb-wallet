package root

import (
	"strings"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/unit"

	walletpage "github.com/monetarium/skarb-wallet/ui/page/wallet"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// tradingGroup is the sidebar's Trading group, between Overview and the
// wallet list, with trading on and its turn-on done. Its rows come with their screens (screens.md
// steps 2-7); until then, the heading.
func (hp *HomePage) tradingGroup() []layout.FlexChild {
	if !walletpage.TradingGroupShown(hp.AssetsManager, hp.tradingWalletID) {
		return nil
	}
	return []layout.FlexChild{
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			label := hp.Theme.Caption(strings.ToUpper(values.String(values.StrTrading)))
			label.Color = hp.Theme.Color.GrayText2
			label.Font.Weight = font.SemiBold
			return layout.Inset{Left: unit.Dp(10)}.Layout(gtx, label.Layout)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		layout.Rigid(hp.Theme.Separator().Layout),
		layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
	}
}
