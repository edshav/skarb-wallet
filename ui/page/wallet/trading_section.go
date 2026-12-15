package wallet

import (
	"errors"
	"runtime"
	"slices"
	"sync"

	"gioui.org/font"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/layout"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	s "github.com/monetarium/skarb-wallet/ui/page/settings"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// tradingRow is what a wallet's Trading section offers.
type tradingRow int

const (
	rowTurnOn   tradingRow = iota // "Trade with this wallet"
	rowProgress                   // the turn-on's progress
	rowReset                      // "Reset trading data", on the trading wallet
	rowSwitch                     // "Trade with this wallet instead"
)

// tradingRowFor is the row of walletID's Trading section, given the trading
// wallet (-1: trading off) and the wallet a turn-on this session started
// still runs with (-1: none).
func tradingRowFor(walletID, tradingID, turningOnID int) tradingRow {
	switch {
	case turningOnID == walletID:
		return rowProgress
	case tradingID == walletID:
		return rowReset
	case tradingID >= 0:
		return rowSwitch
	}
	return rowTurnOn
}

// turnOns holds the turn-ons this session started that still run, by the
// manager they run on: a network switch makes a new manager, whose pages do
// not show the old one's. The pages that show them are rebuilt meanwhile.
var turnOns = struct {
	mu   sync.Mutex
	runs map[*libwallet.AssetsManager]*turnOnRun
}{runs: make(map[*libwallet.AssetsManager]*turnOnRun)}

// turnOnRun is a running turn-on: its wallet and its last progress.
type turnOnRun struct {
	walletID int
	progress turnOnState
}

// runningTurnOn is the turn-on running on mgr, or nil.
func runningTurnOn(mgr *libwallet.AssetsManager) *turnOnRun {
	turnOns.mu.Lock()
	defer turnOns.mu.Unlock()
	return turnOns.runs[mgr]
}

// turningOnID is the wallet a turn-on runs with on mgr, -1 with none.
func turningOnID(mgr *libwallet.AssetsManager) int {
	if run := runningTurnOn(mgr); run != nil {
		return run.walletID
	}
	return -1
}

// startTurnOn records a turn-on on mgr, or returns nil while one runs there.
func startTurnOn(mgr *libwallet.AssetsManager, walletID int) *turnOnRun {
	turnOns.mu.Lock()
	defer turnOns.mu.Unlock()
	if turnOns.runs[mgr] != nil {
		return nil
	}
	run := &turnOnRun{walletID: walletID}
	turnOns.runs[mgr] = run
	return run
}

func endTurnOn(mgr *libwallet.AssetsManager) {
	turnOns.mu.Lock()
	defer turnOns.mu.Unlock()
	delete(turnOns.runs, mgr)
}

// turnOnState keeps a turn-on's stage, and the wallets' sync from the last
// report that had them.
type turnOnState struct {
	mu    sync.Mutex
	stage string
	syncs []libwallet.WalletSync
}

func (st *turnOnState) report(p libwallet.TradingProgress) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.stage = p.Stage
	if p.Stage == libwallet.TradingStageSync {
		st.syncs = p.Syncs
	}
}

func (st *turnOnState) read() (string, []libwallet.WalletSync) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.stage, st.syncs
}

// progressRow is one row of the turn-on's progress: a stage and its state,
// "" while it runs.
type progressRow struct {
	label, status string
}

// turnOnRows is the turn-on's progress at stage, syncs the wallets' last
// reported sync: the login, a row per wallet synced, then the VARDEX
// account's restore once it runs. The wait for an order's cancel shows
// alone: it runs before core's login, or in the cleanup of a turn-on that
// failed after its login.
func turnOnRows(stage string, syncs []libwallet.WalletSync) []progressRow {
	if stage == libwallet.TradingStageCancel {
		return []progressRow{{label: values.String(values.StrCancellingOpenOrder)}}
	}
	done := values.String(values.StrDone)
	login := progressRow{label: values.String(values.StrLoggingInToVARDEX)}
	restoring := stage == libwallet.TradingStageRestoring
	if stage == libwallet.TradingStageSync || restoring {
		login.status = done
	}
	rows := []progressRow{login}
	for _, w := range syncs {
		row := progressRow{values.StringF(values.StrTradingCoinWallet, w.Symbol), values.StringF(values.StrTradingSyncing, int(w.Progress*100))}
		if w.Synced {
			row.status = done
		}
		rows = append(rows, row)
	}
	if restoring {
		rows = append(rows, progressRow{label: values.String(values.StrRestoringVARDEXAccount)})
	}
	return rows
}

// TradingGroupShown is whether the sidebar shows the Trading group: with
// trading on, once a turn-on this session started on mgr is done.
func TradingGroupShown(mgr *libwallet.AssetsManager, tradingID int) bool {
	return tradingGroupShown(tradingID, turningOnID(mgr))
}

func tradingGroupShown(tradingID, turningOnID int) bool { return tradingID >= 0 && turningOnID < 0 }

// tradingShown: trading's screens are desktop only (screens.md).
var tradingShown = runtime.GOOS != "android" && runtime.GOOS != "ios"

// TradingBadge marks the trading wallet in the sidebar and the top bar.
func TradingBadge(th *cryptomaterial.Theme, gtx C) D {
	l := th.Caption(values.String(values.StrTradingBadge))
	l.Font.Weight = font.SemiBold
	return cryptomaterial.LinearLayout{
		Width:      cryptomaterial.WrapContent,
		Height:     cryptomaterial.WrapContent,
		Background: th.Color.Gray2,
		Padding:    layout.Inset{Left: values.MarginPadding6, Right: values.MarginPadding6, Top: values.MarginPadding1, Bottom: values.MarginPadding1},
		Border:     cryptomaterial.Border{Radius: cryptomaterial.Radius(4)},
	}.Layout2(gtx, l.Layout)
}

// tradingSection is the wallet's Trading section in its settings.
func (pg *SettingsPage) tradingSection() layout.Widget {
	return func(gtx C) D {
		if !tradingShown {
			return D{}
		}
		row := tradingRowFor(pg.wallet.GetWalletID(), pg.AssetsManager.TradingWalletID(), turningOnID(pg.AssetsManager))
		var body layout.Widget
		switch row {
		case rowProgress:
			body = pg.tradingProgress
		case rowReset:
			body = pg.sectionContent(pg.tradingAction, values.String(values.StrResetTradingData))
		case rowSwitch:
			body = pg.sectionContent(pg.tradingAction, values.String(values.StrTradeWithThisWalletInstead))
		default:
			body = pg.sectionContent(pg.tradingAction, values.String(values.StrTradeWithThisWallet))
		}
		return pg.pageSections(gtx, values.String(values.StrTrading), body)
	}
}

// tradingProgress is the turn-on's progress, in place of the section's row.
func (pg *SettingsPage) tradingProgress(gtx C) D {
	title := pg.Theme.Body1(values.String(values.StrTurningTradingOn))
	title.Font.Weight = font.SemiBold
	rows := []layout.FlexChild{layout.Rigid(title.Layout)}
	var stage string
	var syncs []libwallet.WalletSync
	if run := runningTurnOn(pg.AssetsManager); run != nil {
		stage, syncs = run.progress.read()
	}
	for _, r := range turnOnRows(stage, syncs) {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: values.MarginPadding12}.Layout(gtx, func(gtx C) D {
				// The label flexed: the section card passes no minimum
				// width, and two rigid children would sit against each other.
				return layout.Flex{}.Layout(gtx,
					layout.Flexed(1, pg.Theme.Body1(r.label).Layout),
					layout.Rigid(func(gtx C) D {
						return layout.Inset{Left: values.MarginPadding12}.Layout(gtx, pg.Theme.Body1(r.status).Layout)
					}),
				)
			})
		}))
	}
	// Trading counts as on once core's VAR wallet exists: a quit from here
	// resumes at the next start.
	if pg.AssetsManager.TradingWalletID() == pg.wallet.GetWalletID() {
		note := pg.Theme.Caption(values.String(values.StrTradingQuitResumes))
		note.Color = pg.Theme.Color.GrayText2
		rows = append(rows, layout.Rigid(layout.Spacer{Height: values.MarginPadding12}.Layout), layout.Rigid(note.Layout))
	}
	return layout.Inset{Bottom: values.MarginPadding24}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// tradingFlow is what a click on the Trading section's row opens.
type tradingFlow int

const (
	flowNone    tradingFlow = iota
	flowRefusal             // the turn-on's refusal for this wallet
	flowTurnOn              // the turn-on dialog
	flowReset               // the reset: startup password, blockers, confirm
	flowSwitch              // the reset, then this wallet's turn-on dialog
)

// tradingFlowFor is the flow of a click on row; refused is whether this
// wallet has a turn-on refusal. A switch checks it before the blockers.
func tradingFlowFor(row tradingRow, refused bool) tradingFlow {
	switch {
	case row == rowReset:
		return flowReset
	case row != rowTurnOn && row != rowSwitch:
		return flowNone
	case refused:
		return flowRefusal
	case row == rowSwitch:
		return flowSwitch
	}
	return flowTurnOn
}

// handleTradingAction runs the Trading section row's flow.
func (pg *SettingsPage) handleTradingAction() {
	row := tradingRowFor(pg.wallet.GetWalletID(), pg.AssetsManager.TradingWalletID(), turningOnID(pg.AssetsManager))
	refusal := pg.turnOnRefusal()
	switch tradingFlowFor(row, refusal != nil) {
	case flowRefusal:
		pg.ParentWindow().ShowModal(refusal)
	case flowTurnOn:
		pg.turnOnTrading()
	case flowReset:
		pg.tradingResetFlow(values.String(values.StrResetTradingData), nil)
	case flowSwitch:
		pg.tradingResetFlow(values.String(values.StrTradeWithThisWalletInstead), pg.turnOnTrading)
	}
}

// turnOnRefusal is the turn-on's refusal that needs no DEX client, shown in
// place of the dialog, or nil.
func (pg *SettingsPage) turnOnRefusal() *modal.InfoModal {
	refusal := func(text string) *modal.InfoModal {
		return modal.NewCustomModal(pg.Load).
			Title(values.String(values.StrTradeWithThisWallet)).
			Body(text).
			SetPositiveButtonText(values.String(values.StrClose))
	}
	cannot := values.String(values.StrWalletCannotTrade) + " "
	secType := sharedW.PassphraseTypePass
	pg.AssetsManager.ReadAppConfigValue(sharedW.StartupSecurityTypeConfigKey, &secType)
	switch {
	case turningOnID(pg.AssetsManager) >= 0:
		return refusal(values.String(values.StrTradingResetWait))
	case !pg.AssetsManager.TradingAvailable():
		return refusal(values.StringF(values.StrTradingNotAvailable, string(pg.AssetsManager.NetType())))
	case pg.wallet.IsWatchingOnlyWallet():
		return refusal(cannot + values.String(values.StrTradingWatchOnly))
	case !pg.wallet.HasWalletSeed():
		return refusal(cannot + values.String(values.StrTradingNoSeedWords))
	case !pg.AssetsManager.IsStartupSecuritySet():
		return refusal(values.String(values.StrTradingNeedsStartupPassword)).
			SetPositiveButtonText(values.String(values.StrSetStartupPassword)).
			SetPositiveButtonCallback(func(_ bool, _ *modal.InfoModal) bool {
				pg.ParentWindow().Display(s.NewAppSettingsPage(pg.Load))
				return true
			})
	case secType == sharedW.PassphraseTypePin:
		return refusal(values.String(values.StrTradingStartupPIN))
	}
	return nil
}

// turnOnTrading opens the turn-on dialog, or its refusal. Once the
// passphrases are checked the dialog closes and the turn-on runs, its
// progress in the Trading section.
func (pg *SettingsPage) turnOnTrading() {
	if refusal := pg.turnOnRefusal(); refusal != nil {
		pg.ParentWindow().ShowModal(refusal)
		return
	}
	walletID := pg.wallet.GetWalletID()
	pg.ParentWindow().ShowModal(newTradingTurnOnModal(pg.Load, func(spending, startup string) turnOnErr {
		decrypt := func(p string) error { _, err := pg.wallet.DecryptSeed(p); return err }
		if e := checkTurnOnPasses(spending, startup, decrypt, pg.AssetsManager.VerifyStartupPassphrase); e != (turnOnErr{}) {
			return e
		}
		mgr := pg.AssetsManager
		run := startTurnOn(mgr, walletID)
		if run == nil {
			return turnOnErr{other: values.String(values.StrTradingResetWait)}
		}
		go func() {
			err := mgr.TurnOnTrading(walletID, spending, startup, func(p libwallet.TradingProgress) {
				run.progress.report(p)
				pg.ParentWindow().Reload()
			})
			endTurnOn(mgr)
			switch {
			case err == nil:
			case pg.AssetsManager != mgr:
				// The network was switched since: its pages show the new one.
				log.Errorf("Turning trading on, on the network switched from: %v", err)
			case mgr.TradingWalletID() == walletID:
				// Trading is on, and a BTC or LTC wallet failed: the next
				// start creates it, as StartTrading finishes a turn-on.
				log.Errorf("Turning trading on: %v", err)
			default:
				pg.ParentWindow().ShowModal(pg.turnOnFailed(err))
			}
			pg.ParentWindow().Reload()
		}()
		return turnOnErr{}
	}))
}

// turnOnFailed is the refusal of a turn-on that started: "already set up"
// offers the reset.
func (pg *SettingsPage) turnOnFailed(err error) *modal.InfoModal {
	m := modal.NewCustomModal(pg.Load).Title(values.String(values.StrTradeWithThisWallet))
	if errors.Is(err, libwallet.ErrTradingTurningOn) {
		return m.Body(values.String(values.StrTradingResetWait)).SetPositiveButtonText(values.String(values.StrClose))
	}
	if !errors.Is(err, libwallet.ErrTradingSetUp) {
		return m.Body(values.StringF(values.StrTradingCouldNotStart, values.TranslateErr(err.Error()))).
			SetPositiveButtonText(values.String(values.StrClose))
	}
	return m.Body(tradingSetUpText(pg.tradingWalletDeleted())).
		SetNegativeButtonText(values.String(values.StrClose)).
		SetPositiveButtonText(values.String(values.StrResetTradingData)).
		SetPositiveButtonCallback(func(_ bool, _ *modal.InfoModal) bool {
			pg.tradingResetFlow(values.String(values.StrResetTradingData), nil)
			return true
		})
}

// tradingResetFlow asks the startup password, checks what a reset of the
// trading data would hit, and shows its refusal, or its confirm and then the
// reset; done, if set, runs after the reset.
func (pg *SettingsPage) tradingResetFlow(title string, done func()) {
	if turningOnID(pg.AssetsManager) >= 0 {
		pg.showTradingRefusal(title, libwallet.ErrTradingTurningOn)
		return
	}
	startupModal := modal.NewCreatePasswordModal(pg.Load).
		EnableName(false).
		EnableConfirmPassword(false).
		Title(title).
		PasswordHint(values.String(values.StrStartupPassword)).
		SetPositiveButtonCallback(func(_, startup string, pm *modal.CreatePasswordModal) bool {
			dust, field, err := checkResetStartup(startup, pg.AssetsManager.VerifyStartupPassphrase, pg.AssetsManager.CheckTradingReset)
			if field != "" {
				pm.SetPasswordError(field)
				return false
			}
			if listedRefusal(err) {
				pg.showTradingRefusal(title, err)
				return true
			} else if err != nil {
				pm.SetError(tradingResetText(err))
				return false
			}
			pg.ParentWindow().ShowModal(newTradingConfirm(pg.Load, title, tradingResetConfirmText(dust), values.String(values.StrReset),
				func(_ *modal.InfoModal) bool {
					if err := pg.AssetsManager.ResetTrading(startup); err != nil {
						pg.showTradingRefusal(title, err)
						return true
					}
					pg.ParentWindow().Reload()
					if done != nil {
						done()
					}
					return true
				}))
			return true
		})
	startupModal.SetPasswordTitleVisibility(false)
	startupModal.AlwaysShowPasswordHint()
	pg.ParentWindow().ShowModal(startupModal)
}

// tradingWalletDeleted is whether the trading wallet was deleted, as it
// failed to load, with core's data kept: its restore from its seed is the way
// out. A failed read names no restore.
func (pg *SettingsPage) tradingWalletDeleted() bool {
	deleted, err := pg.AssetsManager.TradingWalletDeleted()
	return err == nil && deleted
}

// tradingSetUpText is the turn-on's "already set up" refusal, with the
// restore line after a deleted trading wallet.
func tradingSetUpText(deleted bool) string {
	if deleted {
		return values.String(values.StrTradingSetUp) + "\n" + values.String(values.StrTradingRestoreWallet)
	}
	return values.String(values.StrTradingSetUp)
}

// tradingRefusalLines is a listed refusal, with the restore line last after a
// deleted trading wallet. With trading not running because its wallet did not
// open, a restart opens nothing: the line names the wallet's way out instead.
// turningOn is whether a turn-on from Settings runs: without one, the check's
// wait is, with trading on, for a BTC or LTC wallet to sync; with it off, a
// sync is listed, so the wait is only another step holding the turn-on lock.
func tradingRefusalLines(err error, deleted, on, unopened, turningOn bool) []tradingLine {
	if unopenedRefusal(err, unopened) {
		return []tradingLine{{text: values.String(values.StrTradingWalletNotOpened)}}
	}
	lines := tradingResetLines(err, on)
	if !turningOn && errors.Is(err, libwallet.ErrTradingTurningOn) {
		lines = []tradingLine{{text: values.String(values.StrTradingResetSyncing)}}
	}
	if !deleted {
		return lines
	}
	// With trading off after the delete, core holds no VAR wallet: a restart
	// does not open it; restoring it and turning trading on does.
	varNotOpened := values.StringF(values.StrTradingResetNotOpened, "VAR")
	lines = slices.DeleteFunc(lines, func(l tradingLine) bool { return l.text == varNotOpened })
	return append(lines, tradingLine{text: values.String(values.StrTradingRestoreWallet)})
}

// unopenedRefusal is trading not running because its wallet did not open:
// its refusal offers that wallet's removal.
func unopenedRefusal(err error, unopened bool) bool {
	return unopened && errors.Is(err, libwallet.ErrTradingNotRunning)
}

// tradingConfirm is the confirm of a delete, reset or switch, which deletes
// trading data: it takes no Return or Enter of its own, so a reflex key from
// the prompt before it cannot confirm lines not yet read. Escape stays.
type tradingConfirm struct{ *modal.InfoModal }

func (tradingConfirm) KeysToHandle() []event.Filter {
	return []event.Filter{key.Filter{Name: key.NameEscape}}
}

// newTradingConfirm returns it as an app.Modal, so no caller can show the
// InfoModal inside, which takes Return and Enter.
func newTradingConfirm(l *load.Load, title, body, button string, confirmed func(*modal.InfoModal) bool) app.Modal {
	return tradingConfirm{modal.NewCustomModal(l).
		Title(title).
		Body(body).
		SetNegativeButtonText(values.String(values.StrCancel)).
		SetPositiveButtonText(button).
		PositiveButtonStyle(l.Theme.Color.Surface, l.Theme.Color.Danger).
		SetPositiveButtonCallback(func(_ bool, im *modal.InfoModal) bool { return confirmed(im) })}
}

// listedRefusal is whether a refused delete, reset or switch gets its own
// dialog, the list of blockers or the wait line, rather than an error under
// the startup password, which the user can retype.
func listedRefusal(err error) bool {
	var blocked *libwallet.TradingResetBlockedError
	return errors.As(err, &blocked) || errors.Is(err, libwallet.ErrTradingTurningOn) || errors.Is(err, libwallet.ErrTradingNotRunning)
}

// showTradingRefusal shows a refused delete, reset or switch: a line per
// blocker, with the screen that holds its way out.
func (pg *SettingsPage) showTradingRefusal(title string, err error) {
	tradingID := pg.AssetsManager.TradingWalletID()
	bad := pg.AssetsManager.DCRBadWallets()
	unopened := removableUnopened(bad, tradingID)
	lines := tradingRefusalLines(err, pg.tradingWalletDeleted(), tradingID >= 0, unopened, turningOnID(pg.AssetsManager) >= 0)
	// A blocked one starts with its heading; another refusal is a line.
	var blocked *libwallet.TradingResetBlockedError
	heading := errors.As(err, &blocked)
	body := func(gtx C) D {
		var rows []layout.FlexChild
		for i, l := range lines {
			rows = append(rows, layout.Rigid(func(gtx C) D {
				text := pg.Theme.Body2(l.text)
				if i == 0 && heading {
					text.Color = pg.Theme.Color.Danger
					text.Font.Weight = font.SemiBold
				}
				return layout.Inset{Bottom: values.MarginPadding12}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Spacing: layout.SpaceBetween}.Layout(gtx,
						layout.Flexed(1, text.Layout),
						layout.Rigid(func(gtx C) D {
							if l.screen == "" {
								return D{}
							}
							// shortcut: a label; it becomes a link as each
							// screen lands (screens 2-7).
							screen := pg.Theme.Body2(l.screen)
							screen.Font.Weight = font.SemiBold
							return layout.Inset{Left: values.MarginPadding12}.Layout(gtx, screen.Layout)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	}
	refusal := modal.NewCustomModal(pg.Load).
		Title(title).
		UseCustomWidget(body).
		SetPositiveButtonText(values.String(values.StrClose))
	if unopenedRefusal(err, unopened) {
		refusal.SetNegativeButtonText(values.String(values.StrClose)).
			SetPositiveButtonText(values.String(values.StrRemoveWallet)).
			SetPositiveButtonCallback(func(_ bool, _ *modal.InfoModal) bool {
				pg.ParentWindow().ShowModal(RemoveUnopenedTradingWallet(pg.Load, pg.ParentWindow(), tradingID, bad[tradingID].Name))
				return true
			})
	}
	pg.ParentWindow().ShowModal(refusal)
}

// removeIfNamed removes the wallet when the name typed is its own.
func removeIfNamed(typed, name string, remove func() error) (errText string, removed bool) {
	if typed != name {
		return values.String(values.StrWalletNameMismatch), false
	}
	if err := remove(); err != nil {
		return values.TranslateErr(err.Error()), false
	}
	return "", true
}

// RemoveUnopenedTradingWallet asks for the trading wallet that did not open
// as any wallet's delete does, by its name typed, then deletes it: trading goes
// off, its data kept for the reset.
func RemoveUnopenedTradingWallet(l *load.Load, win app.WindowNavigator, walletID int, name string) *modal.TextInputModal {
	return modal.NewTextInputModal(l).
		Hint(values.String(values.StrWalletName)).
		SetTextWithTemplate(modal.RemoveWalletInfoTemplate, name).
		PositiveButtonStyle(l.Theme.Color.Surface, l.Theme.Color.Danger).
		SetPositiveButtonCallback(func(typed string, m *modal.TextInputModal) bool {
			errText, removed := removeIfNamed(typed, name, func() error { return l.AssetsManager.DeleteBadWallet(walletID) })
			if !removed {
				m.SetError(errText)
				return false
			}
			win.ShowModal(modal.NewSuccessModal(l, values.String(values.StrWalletRemoved), modal.DefaultClickFunc()))
			win.Reload()
			return true
		})
}

// UnopenedTradingWallet is the trading wallet when it did not open and the
// refusal's removal takes it: its ID and name.
func UnopenedTradingWallet(mgr *libwallet.AssetsManager) (id int, name string, ok bool) {
	return unopenedTrading(mgr.DCRBadWallets(), mgr.TradingWalletID())
}

// unopenedTrading is UnopenedTradingWallet over the wallets that did not open.
func unopenedTrading(bad map[int]*sharedW.Wallet, id int) (int, string, bool) {
	if !removableUnopened(bad, id) {
		return -1, "", false
	}
	return id, bad[id].Name, true
}

// turnOnErr is what the turn-on dialog shows: under the spending field, under
// the startup field, or as the dialog's error.
type turnOnErr struct{ spending, startup, other string }

// checkResetStartup verifies the startup password before the reset's check,
// which refuses some states (trading not running, a turn-on running) before
// core's login reads the password: a wrong one stays under the field.
func checkResetStartup(startup string, verify func(string) error, check func(string) ([]libwallet.TradingCoin, error)) (dust []libwallet.TradingCoin, field string, err error) {
	if e := checkTurnOnPasses("", startup, func(string) error { return nil }, verify); e.startup != "" {
		return nil, e.startup, nil
	} else if e.other != "" {
		return nil, "", errors.New(e.other)
	}
	dust, err = check(startup)
	return dust, "", err
}

// removableUnopened is whether the trading wallet failed to open and can be
// removed from the refusal: only with its seed backed up or restored, as the
// removal deletes the stored seed with it.
func removableUnopened(bad map[int]*sharedW.Wallet, id int) bool {
	w, ok := bad[id]
	return ok && (w.IsBackedUp || w.IsRestored)
}

// checkTurnOnPasses runs TurnOnTrading's own first checks, so a wrong
// passphrase stays in the dialog, named under its field.
func checkTurnOnPasses(spending, startup string, decrypt, verify func(string) error) turnOnErr {
	if err := decrypt(spending); err != nil {
		if err.Error() == utils.ErrInvalidPassphrase {
			return turnOnErr{spending: values.String(values.StrTradingSpendingInvalid)}
		}
		return turnOnErr{other: values.TranslateErr(err.Error())}
	}
	if err := verify(startup); err != nil {
		if err.Error() == utils.ErrInvalidPassphrase {
			return turnOnErr{startup: values.String(values.StrTradingStartupInvalid)}
		}
		return turnOnErr{other: values.TranslateErr(err.Error())}
	}
	return turnOnErr{}
}
