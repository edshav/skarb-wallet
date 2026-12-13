package wallet

import (
	"sync"
	"sync/atomic"

	"gioui.org/font"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// tradingTurnOnModal is the turn-on dialog: what trading asks of the user,
// then the spending passphrase and the startup password.
type tradingTurnOnModal struct {
	*load.Load
	*cryptomaterial.Modal

	spending, startup  cryptomaterial.Editor
	btnCancel, btnTurn cryptomaterial.Button
	loader             material.LoaderStyle

	busy  atomic.Bool
	errMu sync.Mutex
	err   turnOnErr

	// turnOn runs off the UI goroutine; it returns the errors to show, or
	// none to close the dialog.
	turnOn func(spending, startup string) turnOnErr
}

func newTradingTurnOnModal(l *load.Load, turnOn func(spending, startup string) turnOnErr) *tradingTurnOnModal {
	m := &tradingTurnOnModal{
		Load:      l,
		btnCancel: l.Theme.OutlineButton(values.String(values.StrCancel)),
		btnTurn:   l.Theme.Button(values.String(values.StrTurnOnTrading)),
		loader:    material.Loader(l.Theme.Base),
		turnOn:    turnOn,
	}
	m.Modal = l.Theme.ModalFloatTitle("trading_turn_on_modal", l.IsMobileView(), func(gtx C) {
		gtx.Execute(key.FocusCmd{Tag: m.spending.Editor})
	})
	m.btnCancel.Margin = layout.Inset{Right: values.MarginPadding8}
	m.spending = l.Theme.EditorPassword(new(widget.Editor), values.String(values.StrSpendingPassword))
	m.startup = l.Theme.EditorPassword(new(widget.Editor), values.String(values.StrStartupPassword))
	for _, e := range []*cryptomaterial.Editor{&m.spending, &m.startup} {
		e.Editor.SingleLine, e.Editor.Submit = true, true
	}
	return m
}

func (m *tradingTurnOnModal) OnResume()  {}
func (m *tradingTurnOnModal) OnDismiss() {}

func (m *tradingTurnOnModal) setErr(err turnOnErr) {
	m.errMu.Lock()
	m.err = err
	m.errMu.Unlock()
}

func (m *tradingTurnOnModal) Handle(gtx C) {
	submit, changed := cryptomaterial.HandleEditorEvents(gtx, &m.spending, &m.startup)
	if changed {
		m.setErr(turnOnErr{})
	}
	full := utils.EditorsNotEmpty(m.spending.Editor, m.startup.Editor)
	m.btnTurn.SetEnabled(full)
	if (m.btnTurn.Clicked(gtx) || submit) && full && !m.busy.Load() {
		spending, startup := m.spending.Editor.Text(), m.startup.Editor.Text()
		m.busy.Store(true)
		go func() {
			defer m.busy.Store(false)
			if err := m.turnOn(spending, startup); err != (turnOnErr{}) {
				m.setErr(err)
				m.ParentWindow().Reload()
				return
			}
			m.Dismiss()
		}()
	}
	if (m.btnCancel.Clicked(gtx) || m.Modal.BackdropClicked(gtx, true)) && !m.busy.Load() {
		m.Dismiss()
	}
}

func (m *tradingTurnOnModal) Layout(gtx C) D {
	title := m.Theme.H6(values.String(values.StrTradeWithThisWallet))
	title.Font.Weight = font.SemiBold
	m.errMu.Lock()
	errs := m.err
	m.errMu.Unlock()
	m.spending.SetError(errs.spending)
	m.startup.SetError(errs.startup)
	errText := errs.other
	w := []layout.Widget{
		title.Layout,
		func(gtx C) D { return tradingWarnings(m.Theme, gtx) },
		m.spending.Layout,
		m.startup.Layout,
		func(gtx C) D {
			note := m.Theme.Caption(values.String(values.StrTradingStartupPasswordGuards))
			note.Color = m.Theme.Color.GrayText2
			return note.Layout(gtx)
		},
	}
	if errText != "" {
		e := m.Theme.Body2(errText)
		e.Color = m.Theme.Color.Danger
		w = append(w, e.Layout)
	}
	w = append(w, func(gtx C) D {
		return layout.E.Layout(gtx, func(gtx C) D {
			if m.busy.Load() {
				return m.loader.Layout(gtx)
			}
			return layout.Flex{}.Layout(gtx, layout.Rigid(m.btnCancel.Layout), layout.Rigid(m.btnTurn.Layout))
		})
	})
	return m.Modal.Layout(gtx, w)
}

// tradingWarnings is the box of what turning trading on means, shown before
// the user confirms (plan.md step 5's turn-on text).
func tradingWarnings(th *cryptomaterial.Theme, gtx C) D {
	lines := []layout.FlexChild{layout.Rigid(func(gtx C) D {
		t := th.Body2(values.String(values.StrTradingBeforeTurnOn))
		t.Font.Weight = font.SemiBold
		return t.Layout(gtx)
	})}
	for _, key := range []string{values.StrTradingWarnOneInstall, values.StrTradingWarnDataLost,
		values.StrTradingWarnRestore, values.StrTradingWarnKeepOn, values.StrTradingWarnFirstSync} {
		lines = append(lines, layout.Rigid(func(gtx C) D {
			return layout.Inset{Top: values.MarginPadding6}.Layout(gtx, th.Body2("• "+values.String(key)).Layout)
		}))
	}
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.WrapContent,
		Orientation: layout.Vertical,
		Padding:     layout.UniformInset(values.MarginPadding12),
		Border:      cryptomaterial.Border{Radius: cryptomaterial.Radius(8), Color: th.Color.Warning, Width: values.MarginPadding2},
	}.Layout(gtx, lines...)
}
