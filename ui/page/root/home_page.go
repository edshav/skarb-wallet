// Phase-2 HomePage — minimal real shell for the Monetarium wallet.
//
// Layout: a left-hand wallet list (one entry per loaded Monetarium wallet)
// plus a right-hand subpage area. The first time the page is shown it pushes
// the OverviewPage as the right-hand subpage; clicking a wallet entry replaces
// the subpage with the per-wallet SingleWalletMasterPage so existing pages
// (Send / Receive / Transactions / Settings) keep working unchanged.
//
// The original Cryptopower HomePage also wired Exchange / Governance / Staking
// tabs and a top "create wallet" CTA — out of scope for the v1 fork.
package root

import (
	"fmt"
	"image/color"
	"strings"
	"sync"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/text"
	"gioui.org/unit"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/page/components"
	"github.com/monetarium/skarb-wallet/ui/page/seedbackup"
	"github.com/monetarium/skarb-wallet/ui/page/settings"
	walletpage "github.com/monetarium/skarb-wallet/ui/page/wallet"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// HomePageID is the unique ID of the home page.
const HomePageID = "Home"

// HomePage is the root container while a session is active. It owns the
// per-wallet sidebar and delegates body rendering to its current subpage.
type HomePage struct {
	*app.MasterPage
	*load.Load

	// rendered list of wallets in the sidebar, refreshed on each Layout call.
	walletEntries []walletEntry
	walletsList   layout.List

	// Nav items are hoverable Clickables (not Buttons): the cryptomaterial
	// Button's hover/ink uses Hovered(HighlightColor), and the only
	// transparent-friendly highlight (SurfaceHighlight) is unset (== zero), so
	// flat Buttons showed NO hover/press feedback. A LinearLayout+Clickable
	// uses ClickableStyle.HoverColor (Gray5) directly — the same visible hover
	// the wallet entries already use.
	overviewClick     *cryptomaterial.Clickable
	settingsClick     *cryptomaterial.Clickable
	createWalletClick *cryptomaterial.Clickable

	// selectedWalletID is the wallet whose detail page is currently shown in
	// the body, so its sidebar entry can be highlighted. -1 = none (Overview).
	selectedWalletID int

	// syncOffChecked is set once the start's sync-off warning has had its turn.
	syncOffChecked bool

	// Phone layout. A 220dp sidebar next to the body leaves ~120dp for
	// content on a 360dp-wide phone, which renders every page as an
	// unreadable column of single characters. On mobile the body therefore
	// takes the full width and the same sidebar — same items, same order,
	// same handlers — slides in over it from a title-bar menu button.
	drawerOpen bool
	menuClick  *cryptomaterial.Clickable
	scrimClick *cryptomaterial.Clickable

	// tradingWalletID is the trading wallet, -1 with trading off; read each
	// frame, as the wallet list is.
	tradingWalletID int
	// coinClicks are the Trading group's coin rows and tabs, by coin/tab.
	coinClicks map[string]*cryptomaterial.Clickable
	// The Trading group's coins, read off the frame by tradingCoins.
	coinsMu      sync.Mutex
	coins        []string
	coinsRead    time.Time
	coinsReading bool
}

type walletEntry struct {
	wallet    sharedW.Asset
	click     *cryptomaterial.Clickable
	tabClicks map[string]*cryptomaterial.Clickable
}

// NewHomePage returns a fresh home page.
func NewHomePage(l *load.Load) *HomePage {
	hp := &HomePage{
		MasterPage:        app.NewMasterPage(HomePageID),
		Load:              l,
		walletsList:       layout.List{Axis: layout.Vertical},
		overviewClick:     l.Theme.NewClickable(true),
		settingsClick:     l.Theme.NewClickable(true),
		createWalletClick: l.Theme.NewClickable(true),
		menuClick:         l.Theme.NewClickable(true),
		scrimClick:        l.Theme.NewClickable(false),
		selectedWalletID:  -1,
		tradingWalletID:   -1,
	}

	return hp
}

// navRow renders a single flat sidebar navigation row: a hoverable Clickable
// (so it shows the standard Gray5 hover + press feedback) wrapping a label.
func (hp *HomePage) navRow(gtx layout.Context, click *cryptomaterial.Clickable, label string, textColor color.NRGBA) layout.Dimensions {
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.WrapContent,
		Clickable:   click,
		Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(8)},
		Padding:     layout.Inset{Top: unit.Dp(9), Bottom: unit.Dp(9), Left: unit.Dp(10), Right: unit.Dp(10)},
		Orientation: layout.Vertical,
	}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := hp.Theme.Body1(label)
			lbl.Color = textColor
			lbl.Font.Weight = font.Medium
			return lbl.Layout(gtx)
		}),
	)
}

func (hp *HomePage) navIconButton(gtx layout.Context, click *cryptomaterial.Clickable) layout.Dimensions {
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.WrapContent,
		Height:      cryptomaterial.WrapContent,
		Clickable:   click,
		Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(8)},
		Padding:     layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(8), Right: unit.Dp(8)},
		Orientation: layout.Horizontal,
		Alignment:   layout.Middle,
	}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			ic := hp.Theme.NewIcon(hp.Theme.Icons.ActionSettings)
			ic.Color = hp.Theme.Color.GrayText1
			return ic.Layout20dp(gtx)
		}),
	)
}

func (e *walletEntry) tabClick(l *load.Load, key string) *cryptomaterial.Clickable {
	if e.tabClicks == nil {
		e.tabClicks = make(map[string]*cryptomaterial.Clickable)
	}
	c, ok := e.tabClicks[key]
	if !ok || c == nil {
		c = l.Theme.NewClickable(true)
		e.tabClicks[key] = c
	}
	return c
}

func (hp *HomePage) currentWalletPage() *walletpage.SingleWalletMasterPage {
	p, ok := hp.CurrentPage().(*walletpage.SingleWalletMasterPage)
	if !ok {
		return nil
	}
	return p
}

func (hp *HomePage) openWalletTab(w sharedW.Asset, tab string) {
	if w == nil {
		return
	}
	if wp := hp.currentWalletPage(); wp != nil && wp.WalletID() == w.GetWalletID() {
		wp.SelectTab(tab)
		return
	}
	walletpage.SetSelectedTab(w.GetWalletID(), tab)
	hp.openWallet(w)
}

// ID returns the page ID.
func (hp *HomePage) ID() string { return HomePageID }

// OnNavigatedTo seeds the sidebar from AssetsManager and pushes Overview.
// Also kicks off SPV for any wallet that has the AutoSync flag turned on
// (set in start_page.go when the user opts into "recommended" setup) so the
// user lands on a syncing wallet rather than having to click "Start sync"
// every launch.
func (hp *HomePage) OnNavigatedTo() {
	hp.refreshWalletList()
	if hp.Load.ToggleSync == nil {
		hp.Load.ToggleSync = hp.toggleWalletSync
	}
	if hp.CurrentPage() == nil {
		hp.showOverview()
	}
	hp.maybeAutoSync()
	hp.warnSyncOffAtStart()
}

// maybeAutoSync scans every loaded wallet and starts SPV in the background
// for those autoSyncs picks.
func (hp *HomePage) maybeAutoSync() {
	for _, w := range hp.AssetsManager.AllWallets() {
		if !w.IsConnectedToNetwork() && autoSyncs(w) {
			hp.startSpv(w)
		}
	}
}

// autoSyncs reports whether maybeAutoSync starts w's sync: w asked for it and
// needs no unlock. A locked wallet with no discovered accounts is skipped
// rather than ambushing the user with a password modal during page entry;
// they see the inactive sync indicator and can click Start sync to unlock.
func autoSyncs(w sharedW.Asset) bool {
	return w.ReadBoolConfigValueForKey(sharedW.AutoSyncConfigKey, false) &&
		!(w.IsLocked() && !w.IsWatchingOnlyWallet() && !w.ContainsDiscoveredAccounts())
}

// showOverview pushes the per-asset Overview page onto the body. Wired into
// the wallet-detail subpage as its "back" callback so the top-left arrow on
// each wallet sub-screen returns the user to the dashboard.
func (hp *HomePage) showOverview() {
	hp.selectedWalletID = -1
	// Hand the OverviewPage a callback so clicking a wallet card jumps
	// straight into its detail page — same target as a sidebar entry click.
	hp.Display(NewOverviewPage(hp.Load, func() {}, hp.openWallet))
}

// OpenWallet opens w's detail page on its Info tab inside this HomePage.
// Exported for the start page and the in-app create/restore flows: a freshly
// created or restored wallet must land on Info, not on a tab remembered for a
// recycled wallet ID (e.g. testnet Transactions → mainnet wallet #1). Clears
// the remembered tab for this ID before opening. Safe right after constructing
// the HomePage — OnNavigatedTo only pushes Overview when no subpage is set yet.
func (hp *HomePage) OpenWallet(w sharedW.Asset) {
	if w != nil {
		walletpage.ClearSelectedTab(w.GetWalletID())
	}
	hp.openWallet(w)
}

// openWallet swaps the body subpage to a per-wallet detail page. Shared
// between sidebar entries and Overview cards. Restores the last tab for this
// wallet ID when one was remembered (unlike OpenWallet, which forces Info).
func (hp *HomePage) openWallet(w sharedW.Asset) {
	hp.selectedWalletID = w.GetWalletID()
	// PushAndNavigate silently drops a Display() whose new page shares the
	// current top's ID — and every SingleWalletMasterPage uses the same
	// MainPageID. So when one wallet's detail page is already showing, clicking
	// a different wallet (sidebar or Overview) was a no-op: the switch never
	// happened. Close the open wallet page first so the new wallet's page
	// actually replaces it.
	if hp.CurrentPageID() == walletpage.MainPageID {
		hp.CloseCurrentPage()
	}
	hp.Display(walletpage.NewSingleWalletMasterPage(hp.Load, w, hp.showOverview))
}

// toggleWalletSync is the v1 Monetarium ToggleSync implementation. It runs SPV
// directly: no internet-connectivity polling, no low-storage modal. The
// unlock(b) callback flips a UI hint to "syncing"; SPV requires the wallet to
// either be a watch-only wallet, already discovered, or unlocked beforehand.
//
// The full Cryptopower flow (see .phase1-stubs-replaced/home_page.go.orig) had
// password prompts, low-storage warnings, and connectivity polling — restore
// those once HomePage owns proper modal scaffolding.
func (hp *HomePage) toggleWalletSync(wallet sharedW.Asset, unlock load.NeedUnlockRestore) {
	if wallet == nil {
		return
	}
	if wallet.IsConnectedToNetwork() {
		stop := func() {
			wallet.EnableSyncShuttingDown()
			go wallet.CancelSync()
			if unlock != nil {
				unlock(false)
			}
		}
		// The DEX's VAR wallet syncs through the trading wallet's sync.
		if wallet.GetWalletID() != hp.AssetsManager.TradingWalletID() ||
			components.ShowSwapWarning(hp.Load, hp.ParentWindow(), components.WarnSyncOff, "", stop) == nil {
			stop()
		}
		return
	}
	if !wallet.ContainsDiscoveredAccounts() && wallet.IsLocked() && !wallet.IsWatchingOnlyWallet() {
		// Fresh wallet with a spending password and no discovered accounts.
		// SPV needs the wallet unlocked so it can derive addresses while
		// scanning. Prompt for the password, unlock, then start SPV.
		hp.promptUnlockAndSync(wallet, unlock)
		return
	}
	if unlock != nil {
		unlock(true)
	}
	hp.startSpv(wallet)
}

// promptUnlockAndSync shows a password modal, unlocks the wallet on success
// and kicks off SPV sync. Replaces the older silent log.Warn that left the
// "Start sync" button visibly inert for any wallet protected by a spending
// password.
func (hp *HomePage) promptUnlockAndSync(wallet sharedW.Asset, unlock load.NeedUnlockRestore) {
	if unlock != nil {
		unlock(false)
	}
	pwModal := modal.NewCreatePasswordModal(hp.Load).
		EnableName(false).
		EnableConfirmPassword(false).
		Title(values.String(values.StrUnlockWithPassword)).
		PasswordHint(values.String(values.StrSpendingPassword)).
		SetCancelable(true).
		SetNegativeButtonText(values.String(values.StrCancel)).
		SetPositiveButtonText(values.String(values.StrUnlock)).
		SetPositiveButtonCallback(func(_, password string, m *modal.CreatePasswordModal) bool {
			start, err := unlockForSync(wallet, password)
			if err != nil {
				m.SetError(err.Error())
				return false
			}
			m.Dismiss()
			if unlock != nil {
				unlock(true)
			}
			go start()
			return true
		})
	hp.ParentWindow().ShowModal(pwModal)
}

// unlockForSync unlocks wallet and returns the start of its sync. If the sync
// does not start, a wallet that was locked before is locked again, unless
// another sync runs: its end locks the wallet.
func unlockForSync(wallet sharedW.Asset, password string) (start func(), err error) {
	wasLocked := wallet.IsLocked()
	if err := wallet.UnlockWallet(password); err != nil {
		return nil, err
	}
	return func() {
		if err := wallet.SpvSync(); err != nil {
			log.Errorf("SpvSync(%s): %v", wallet.GetWalletName(), err)
			if wasLocked && !wallet.IsConnectedToNetwork() {
				wallet.LockWallet()
			}
		}
	}, nil
}

// startSpv launches SPV in the background and routes any error through the
// log. Centralised so both the locked-then-unlocked and the already-unlocked
// paths use identical lifecycle handling.
func (hp *HomePage) startSpv(wallet sharedW.Asset) {
	go func() {
		if err := wallet.SpvSync(); err != nil {
			log.Errorf("SpvSync(%s): %v", wallet.GetWalletName(), err)
		}
	}()
}

// OnNavigatedFrom is called when the page is removed from the display.
func (hp *HomePage) OnNavigatedFrom() {
	if cur := hp.CurrentPage(); cur != nil {
		cur.OnNavigatedFrom()
	}
}

// HandleUserInteractions wires sidebar clicks to subpage transitions.
func (hp *HomePage) HandleUserInteractions(gtx layout.Context) {
	// On a phone every one of these is reached through the drawer, so each
	// must close it — otherwise the page they open stays hidden behind the
	// panel that launched it.
	if hp.menuClick.Clicked(gtx) {
		hp.drawerOpen = !hp.drawerOpen
	}
	if hp.scrimClick.Clicked(gtx) {
		hp.drawerOpen = false
	}
	if hp.overviewClick.Clicked(gtx) {
		hp.drawerOpen = false
		hp.showOverview()
	}
	if hp.settingsClick.Clicked(gtx) {
		hp.drawerOpen = false
		// AppSettingsPage hosts the network (mainnet ↔ testnet) switcher,
		// language, theme, and other process-wide knobs. It's a top-level
		// modal-style page rather than a wallet-scoped one.
		hp.ParentWindow().Display(settings.NewAppSettingsPage(hp.Load))
	}
	if hp.createWalletClick.Clicked(gtx) {
		hp.drawerOpen = false
		// Reuse the onboarding wallet-creation flow. (The wallet-selector page
		// that used to host "Add wallet" is unused in this fork, so without
		// this button there was no in-app way to create a second wallet after
		// onboarding.) The callback mirrors onboarding: mark the new wallet
		// for auto-sync, pop back home (the sidebar refreshes every Layout),
		// then force the seed-backup flow for a freshly created wallet —
		// restored/watch-only wallets skip it (seed already held / no seed).
		hp.ParentWindow().Display(components.NewCreateWallet(hp.Load, func(newWallet sharedW.Asset) {
			hp.ParentWindow().CloseCurrentPage()
			if newWallet == nil {
				return
			}
			newWallet.SaveUserConfigValue(sharedW.AutoSyncConfigKey, true)
			// Land on the new wallet's Info page in every branch — this
			// path used to leave the body on the dashboard / previously
			// opened wallet. For a freshly created wallet the open happens
			// in the post-backup redirect: by then VerifySeedForWallet has
			// set IsBackedUp, so SingleWalletMasterPage won't stack its own
			// "Backup now or later?" prompt on top of the forced flow.
			if newWallet.IsWatchingOnlyWallet() {
				hp.OpenWallet(newWallet) // Info, not a remembered tab
				return
			}
			if dcrW, ok := newWallet.(*dcr.Asset); ok && dcrW.IsRestored {
				hp.OpenWallet(newWallet)
				return
			}
			currentID := hp.ParentWindow().CurrentPageID()
			hp.ParentWindow().Display(seedbackup.NewBackupInstructionsPage(hp.Load, newWallet,
				func(_ *load.Load, navigator app.WindowNavigator) {
					hp.OpenWallet(newWallet)
					navigator.ClosePagesAfter(currentID)
				}))
		}))
	}
	for i := range hp.walletEntries {
		entry := &hp.walletEntries[i]
		if entry.click != nil && entry.click.Clicked(gtx) {
			// Keep the phone drawer open so the submenu under the
			// name is visible; picking a tab below closes it.
			hp.openWallet(entry.wallet)
		}
		if entry.wallet == nil {
			continue
		}
		for _, tab := range walletpage.TabsForWallet(entry.wallet) {
			if entry.tabClick(hp.Load, tab).Clicked(gtx) {
				hp.drawerOpen = false
				hp.openWalletTab(entry.wallet, tab)
			}
		}
	}
	hp.handleTradingClicks(gtx)
	if cur := hp.CurrentPage(); cur != nil {
		cur.HandleUserInteractions(gtx)
	}
}

// Layout draws sidebar + subpage.
func (hp *HomePage) Layout(gtx layout.Context) layout.Dimensions {
	hp.refreshWalletList()
	hp.tradingWalletID = hp.AssetsManager.TradingWalletID()
	// Header wallet dropdown switches the page's wallet in place without
	// going through openWallet, so selectedWalletID would stay on the
	// previous wallet. Follow the page that's actually showing.
	if wp := hp.currentWalletPage(); wp != nil {
		hp.selectedWalletID = wp.WalletID()
	}
	if hp.IsMobileView() {
		return hp.layoutMobile(gtx)
	}
	return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
		layout.Rigid(hp.layoutSidebar),
		layout.Flexed(1, hp.layoutBody),
	)
}

// layoutMobile gives the body the whole screen and puts the sidebar behind a
// menu button, because side-by-side does not fit: the sidebar is a fixed
// 220dp and a phone is ~360dp wide, so the body was left with a strip too
// narrow to lay out a single word — every page rendered as a column of
// one-character lines.
//
// Nothing is dropped or reordered. The drawer renders the very same
// layoutSidebar, so its navigation, the wallet list and their handlers are
// the desktop ones; the only difference is that it overlays the body instead
// of sitting beside it, and closes after a tap so the body is never left
// under a panel.
func (hp *HomePage) layoutMobile(gtx layout.Context) layout.Dimensions {
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(hp.layoutMobileTopBar),
				layout.Flexed(1, hp.layoutBody),
			)
		}),
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			if !hp.drawerOpen {
				return layout.Dimensions{}
			}
			return hp.layoutDrawer(gtx)
		}),
	)
}

// layoutMobileTopBar is the phone's entry point to the sidebar: a menu button
// plus the brand and network, mirroring the sidebar header so the user always
// knows which network they are on — the same two facts the desktop sidebar
// shows permanently.
func (hp *HomePage) layoutMobileTopBar(gtx layout.Context) layout.Dimensions {
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.WrapContent,
		Background:  hp.Theme.Color.Surface,
		Padding:     layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10), Left: unit.Dp(8), Right: unit.Dp(12)},
		Orientation: layout.Horizontal,
		Alignment:   layout.Middle,
	}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return cryptomaterial.LinearLayout{
				Width:       cryptomaterial.WrapContent,
				Height:      cryptomaterial.WrapContent,
				Clickable:   hp.menuClick,
				Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(8)},
				Padding:     layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(6), Left: unit.Dp(10), Right: unit.Dp(10)},
				Orientation: layout.Vertical,
			}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					// Three bars drawn from the theme separator: the icon set
					// has no hamburger, and importing one for three
					// rectangles would be heavier than drawing them.
					bar := func(gtx layout.Context) layout.Dimensions {
						gtx.Constraints.Min.X = gtx.Dp(unit.Dp(18))
						return hp.Theme.SeparatorVertical(gtx.Dp(unit.Dp(2)), gtx.Dp(unit.Dp(18))).Layout(gtx)
					}
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(bar),
						layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
						layout.Rigid(bar),
						layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
						layout.Rigid(bar),
					)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(6)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					t := hp.Theme.Body1(values.String(values.StrAppWallet))
					t.Font.Weight = font.Bold
					return t.Layout(gtx)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					net := hp.Theme.Caption(string(hp.AssetsManager.NetType()))
					net.Color = hp.Theme.Color.GrayText3
					return net.Layout(gtx)
				}),
			)
		}),
	)
}

// layoutDrawer overlays the sidebar plus a scrim that closes it. The sidebar
// keeps its fixed width, which is what makes it the same panel as on desktop
// rather than a stretched phone-only variant.
func (hp *HomePage) layoutDrawer(gtx layout.Context) layout.Dimensions {
	return layout.Stack{}.Layout(gtx,
		layout.Expanded(func(gtx layout.Context) layout.Dimensions {
			return cryptomaterial.LinearLayout{
				Width:       cryptomaterial.MatchParent,
				Height:      cryptomaterial.MatchParent,
				Background:  hp.Theme.Color.Gray3,
				Clickable:   hp.scrimClick,
				Orientation: layout.Vertical,
			}.Layout(gtx)
		}),
		layout.Stacked(func(gtx layout.Context) layout.Dimensions {
			return hp.layoutSidebar(gtx)
		}),
	)
}

func (hp *HomePage) layoutSidebar(gtx layout.Context) layout.Dimensions {
	const sidebarWidth = 220
	gtx.Constraints.Min.X = gtx.Dp(unit.Dp(sidebarWidth))
	gtx.Constraints.Max.X = gtx.Constraints.Min.X

	overviewColor := hp.Theme.Color.GrayText1
	if overviewSelected(hp.selectedWalletID, hp.tradingPageOpen()) {
		overviewColor = hp.Theme.Color.Primary
	}

	children := []layout.FlexChild{
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			t := hp.Theme.H6(values.String(values.StrAppWallet))
			t.Font.Weight = font.Bold
			return t.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			net := hp.Theme.Caption(string(hp.AssetsManager.NetType()))
			net.Color = hp.Theme.Color.GrayText3
			return net.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(14)}.Layout),
		layout.Rigid(hp.Theme.Separator().Layout),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		// Overview + app-settings gear on one row.
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return hp.navRow(gtx, hp.overviewClick, values.String(values.StrOverview), overviewColor)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return hp.navIconButton(gtx, hp.settingsClick)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
		layout.Rigid(hp.Theme.Separator().Layout),
		layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
	}
	children = append(children, hp.tradingGroup()...)
	children = append(children,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					label := hp.Theme.Caption(strings.ToUpper(values.String(values.StrWallets)))
					label.Color = hp.Theme.Color.GrayText2
					label.Font.Weight = font.SemiBold
					return label.Layout(gtx)
				}),
				layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					count := hp.Theme.Caption(fmt.Sprintf("%d", len(hp.walletEntries)))
					count.Color = hp.Theme.Color.GrayText3
					return count.Layout(gtx)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return hp.navRow(gtx, hp.createWalletClick, values.String(values.StrCreateWallet), hp.Theme.Color.Primary)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if len(hp.walletEntries) == 0 {
				empty := hp.Theme.Body2(values.String(values.StrnoValidWalletFound))
				empty.Alignment = text.Start
				empty.Color = hp.Theme.Color.GrayText3
				return empty.Layout(gtx)
			}
			return hp.walletsList.Layout(gtx, len(hp.walletEntries), func(gtx layout.Context, i int) layout.Dimensions {
				return hp.layoutWalletEntry(gtx, &hp.walletEntries[i])
			})
		}),
	)

	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.MatchParent,
		Background:  hp.Theme.Color.Surface,
		Padding:     layout.UniformInset(unit.Dp(16)),
		Orientation: layout.Vertical,
	}.Layout(gtx, children...)
}

func (hp *HomePage) layoutWalletEntry(gtx layout.Context, e *walletEntry) layout.Dimensions {
	selected := e.wallet.GetWalletID() == hp.selectedWalletID
	bg := color.NRGBA{} // transparent
	nameColor := hp.Theme.Color.GrayText1
	nameWeight := font.Medium
	if selected {
		bg = hp.Theme.Color.Gray5
		nameColor = hp.Theme.Color.Primary
		nameWeight = font.SemiBold
	}

	header := func(gtx layout.Context) layout.Dimensions {
		return cryptomaterial.LinearLayout{
			Width:       cryptomaterial.MatchParent,
			Height:      cryptomaterial.WrapContent,
			Background:  bg,
			Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(8)},
			Padding:     layout.Inset{Top: unit.Dp(8), Bottom: unit.Dp(8), Left: unit.Dp(10), Right: unit.Dp(10)},
			Clickable:   e.click,
			Orientation: layout.Vertical,
		}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						lbl := hp.Theme.Body1(e.wallet.GetWalletName())
						lbl.Color = nameColor
						lbl.Font.Weight = nameWeight
						lbl.MaxLines = 1
						return lbl.Layout(gtx)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						if e.wallet.GetWalletID() != hp.tradingWalletID {
							return layout.Dimensions{}
						}
						return layout.Inset{Left: unit.Dp(6), Right: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							return walletpage.TradingBadge(hp.Theme, gtx)
						})
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						ic := hp.Theme.Icons.ChevronRight
						if selected {
							ic = hp.Theme.Icons.ChevronDown
						}
						icon := hp.Theme.NewIcon(ic)
						icon.Color = hp.Theme.Color.GrayText3
						return icon.Layout16dp(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(1)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				meta := hp.Theme.Caption(fmt.Sprintf("ID #%d", e.wallet.GetWalletID()))
				meta.Color = hp.Theme.Color.GrayText3
				return meta.Layout(gtx)
			}),
		)
	}

	if !selected {
		return layout.Inset{Bottom: unit.Dp(4)}.Layout(gtx, header)
	}

	selectedTab := ""
	if wp := hp.currentWalletPage(); wp != nil {
		selectedTab = wp.SelectedTab()
	}
	tabs := walletpage.TabsForWallet(e.wallet)
	children := []layout.FlexChild{
		layout.Rigid(header),
		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
	}
	for _, tab := range tabs {
		tab := tab
		tabColor := hp.Theme.Color.GrayText1
		if selectedTab == tab {
			tabColor = hp.Theme.Color.Primary
		}
		children = append(children, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Left: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return hp.navRow(gtx, e.tabClick(hp.Load, tab), values.String(tab), tabColor)
			})
		}))
	}
	return layout.Inset{Bottom: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (hp *HomePage) layoutBody(gtx layout.Context) layout.Dimensions {
	current := hp.CurrentPage()
	if current == nil {
		return cryptomaterial.LinearLayout{
			Width:     cryptomaterial.MatchParent,
			Height:    cryptomaterial.MatchParent,
			Direction: layout.Center,
		}.Layout(gtx, layout.Rigid(hp.Theme.Body1(values.String(values.StrLoading)).Layout))
	}
	return current.Layout(gtx)
}

// refreshWalletList rebuilds the sidebar entry list from AssetsManager,
// preserving click state for wallets that are still present. New wallets get
// a freshly initialised Clickable; gone wallets are dropped.
func (hp *HomePage) refreshWalletList() {
	wallets := hp.AssetsManager.AllWallets()

	existing := make(map[int]walletEntry, len(hp.walletEntries))
	for _, entry := range hp.walletEntries {
		existing[entry.wallet.GetWalletID()] = entry
	}

	out := make([]walletEntry, 0, len(wallets))
	for _, w := range wallets {
		entry := walletEntry{wallet: w}
		if prev, ok := existing[w.GetWalletID()]; ok {
			entry.click = prev.click
			entry.tabClicks = prev.tabClicks
		}
		if entry.click == nil {
			entry.click = hp.Theme.NewClickable(true)
		}
		if entry.tabClicks == nil {
			entry.tabClicks = make(map[string]*cryptomaterial.Clickable)
		}
		out = append(out, entry)
	}
	hp.walletEntries = out
}

// syncOffAtStart reports whether w, the trading wallet, stays without sync
// once maybeAutoSync has run.
func syncOffAtStart(w sharedW.Asset) bool {
	return w != nil && !w.IsConnectedToNetwork() && !autoSyncs(w)
}

// warnSyncOffAtStart shows the swap warning once per start when a match is
// active and the trading wallet does not sync: its swaps cannot progress.
func (hp *HomePage) warnSyncOffAtStart() {
	if hp.syncOffChecked {
		return
	}
	hp.syncOffChecked = true
	w := hp.AssetsManager.WalletWithID(hp.AssetsManager.TradingWalletID())
	if !syncOffAtStart(w) {
		return
	}
	components.ShowSwapWarning(hp.Load, hp.ParentWindow(), components.WarnSyncOffAtStart, "", func() {
		turnSyncOn(w, hp.toggleWalletSync)
	})
}

// turnSyncOn turns w's sync on through toggle and, as the sync switch does,
// saves the choice for later starts. A sync already running is left alone.
func turnSyncOn(w sharedW.Asset, toggle func(sharedW.Asset, load.NeedUnlockRestore)) {
	if w.IsConnectedToNetwork() {
		return
	}
	toggle(w, func(on bool) { w.SaveUserConfigValue(sharedW.AutoSyncConfigKey, on) })
}
