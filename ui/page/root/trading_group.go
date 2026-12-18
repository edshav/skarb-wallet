package root

import (
	"strings"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/unit"

	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/page/trading"
	walletpage "github.com/monetarium/skarb-wallet/ui/page/wallet"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// tradingGroup is the sidebar's Trading group, between Overview and the
// wallet list, with trading on and its turn-on done: Markets (screens.md
// steps 4-5), then a page per coin core holds besides VAR (step 3), each
// opening into its tabs as a wallet does, then Bond (step 2). The other rows
// come with their screens (step 7).
func (hp *HomePage) tradingGroup() []layout.FlexChild {
	if !walletpage.TradingGroupShown(hp.AssetsManager, hp.tradingWalletID) {
		return nil
	}
	children := []layout.FlexChild{
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			label := hp.Theme.Caption(strings.ToUpper(values.String(values.StrTrading)))
			label.Color = hp.Theme.Color.GrayText2
			label.Font.Weight = font.SemiBold
			return layout.Inset{Left: unit.Dp(10)}.Layout(gtx, label.Layout)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			color := hp.Theme.Color.GrayText1
			if hp.marketsOpen() {
				color = hp.Theme.Color.Primary
			}
			return hp.navRow(gtx, hp.coinClick(values.StrMarkets, ""), values.String(values.StrMarkets), color)
		}),
	}
	page := hp.currentCoinPage()
	for _, coin := range hp.tradingCoins() {
		children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return hp.layoutCoinEntry(gtx, coin, page)
		}))
	}
	return append(children,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			color := hp.Theme.Color.GrayText1
			if hp.bondOpen() {
				color = hp.Theme.Color.Primary
			}
			return hp.navRow(gtx, hp.coinClick(values.StrBond, ""), values.String(values.StrBond), color)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		layout.Rigid(hp.Theme.Separator().Layout),
		layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
	)
}

// layoutCoinEntry is a coin's row, with its tabs under it while its page
// shows.
func (hp *HomePage) layoutCoinEntry(gtx layout.Context, coin string, page *trading.CoinPage) layout.Dimensions {
	selected := page != nil && page.Symbol() == coin
	color := hp.Theme.Color.GrayText1
	if selected {
		color = hp.Theme.Color.Primary
	}
	rows := []layout.FlexChild{layout.Rigid(func(gtx layout.Context) layout.Dimensions {
		return hp.navRow(gtx, hp.coinClick(coin, ""), coin, color)
	})}
	if selected {
		for _, tab := range trading.CoinTabs {
			tabColor := hp.Theme.Color.GrayText1
			if page.SelectedTab() == tab {
				tabColor = hp.Theme.Color.Primary
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Inset{Left: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return hp.navRow(gtx, hp.coinClick(coin, tab), values.String(tab), tabColor)
				})
			}))
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

// coinClick is the click of a coin's row, tab "", or of one of its tabs; or
// of the Markets or Bond row, by its key.
func (hp *HomePage) coinClick(coin, tab string) *cryptomaterial.Clickable {
	if hp.coinClicks == nil {
		hp.coinClicks = make(map[string]*cryptomaterial.Clickable)
	}
	key := coin + "/" + tab
	if hp.coinClicks[key] == nil {
		hp.coinClicks[key] = hp.Theme.NewClickable(true)
	}
	return hp.coinClicks[key]
}

// handleTradingClicks opens Markets, a coin's page, on Info from its row, or
// Bond.
func (hp *HomePage) handleTradingClicks(gtx layout.Context) {
	// The group gone (trading off, as after the unopened wallet's removal),
	// a page of it left showing would say trading is not running.
	if hp.tradingPageOpen() && !walletpage.TradingGroupShown(hp.AssetsManager, hp.tradingWalletID) {
		hp.showOverview()
	}
	if hp.coinClick(values.StrMarkets, "").Clicked(gtx) {
		hp.drawerOpen = false
		hp.selectedWalletID = -1
		if !hp.marketsOpen() {
			hp.Display(trading.NewMarketsPage(hp.Load))
		}
	}
	for _, coin := range hp.tradingCoins() {
		for _, tab := range append([]string{""}, trading.CoinTabs...) {
			if !hp.coinClick(coin, tab).Clicked(gtx) {
				continue
			}
			hp.drawerOpen = false
			if tab == "" {
				tab = values.StrInfo
			}
			hp.openCoin(coin, tab)
		}
	}
	if hp.coinClick(values.StrBond, "").Clicked(gtx) {
		hp.drawerOpen = false
		hp.selectedWalletID = -1
		if !hp.bondOpen() {
			hp.Display(trading.NewBondPage(hp.Load, func(coin string) { hp.openCoin(coin, values.StrReceive) }))
		}
	}
}

func (hp *HomePage) marketsOpen() bool {
	_, ok := hp.CurrentPage().(*trading.MarketsPage)
	return ok
}

func (hp *HomePage) bondOpen() bool {
	_, ok := hp.CurrentPage().(*trading.BondPage)
	return ok
}

// tradingPageOpen reports whether a page of the Trading group shows.
func (hp *HomePage) tradingPageOpen() bool {
	return hp.marketsOpen() || hp.bondOpen() || hp.currentCoinPage() != nil
}

func (hp *HomePage) currentCoinPage() *trading.CoinPage {
	p, _ := hp.CurrentPage().(*trading.CoinPage)
	return p
}

// overviewSelected: Overview is the open page when no wallet is (walletID
// -1) and no page of the Trading group is either, which also leaves walletID
// at -1.
func overviewSelected(walletID int, tradingOpen bool) bool {
	return walletID < 0 && !tradingOpen
}

// openCoin shows coin's page on tab.
func (hp *HomePage) openCoin(coin, tab string) {
	hp.selectedWalletID = -1
	if p := hp.currentCoinPage(); p != nil && p.Symbol() == coin {
		p.SelectTab(tab)
		return
	}
	hp.Display(trading.NewCoinPage(hp.Load, coin, tab))
}

// tradingCoins is the coin list last read, read again off the frame at most
// every coinsTick: core's wallet lock can be held for seconds, as by a
// spending passphrase change.
func (hp *HomePage) tradingCoins() []string {
	hp.coinsMu.Lock()
	defer hp.coinsMu.Unlock()
	if !hp.coinsReading && time.Since(hp.coinsRead) >= coinsTick {
		hp.coinsReading = true
		go func() {
			coins := hp.AssetsManager.TradingCoins()
			hp.coinsMu.Lock()
			hp.coins, hp.coinsRead, hp.coinsReading = coins, time.Now(), false
			hp.coinsMu.Unlock()
			hp.ParentWindow().Reload()
		}()
	}
	return hp.coins
}

const coinsTick = 2 * time.Second
