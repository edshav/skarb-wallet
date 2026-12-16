package trading

import (
	"fmt"
	"sync"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/widget/material"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// extraBondModal confirms an extra bond for each of the account's
// penalties that has none.
type extraBondModal struct {
	*load.Load
	*cryptomaterial.Modal

	st      *libwallet.BondStatus
	coin    *libwallet.BondChoice
	needs   uint64
	receive func(coin string)
	confirm func() error // runs off the frame

	btnCancel, btnConfirm cryptomaterial.Button
	link                  *cryptomaterial.Clickable
	loader                material.LoaderStyle

	mu   sync.Mutex
	busy bool
	err  string
}

func newExtraBondModal(l *load.Load, st *libwallet.BondStatus, coin *libwallet.BondChoice, needs uint64, receive func(coin string), confirm func() error) *extraBondModal {
	m := &extraBondModal{
		Load:       l,
		Modal:      l.Theme.ModalFloatTitle("trading_extra_bond_modal", l.IsMobileView(), nil),
		st:         st,
		coin:       coin,
		needs:      needs,
		receive:    receive,
		confirm:    confirm,
		btnCancel:  l.Theme.OutlineButton(values.String(values.StrCancel)),
		btnConfirm: l.Theme.Button(values.String(values.StrConfirm)),
		link:       l.Theme.NewClickable(true),
		loader:     material.Loader(l.Theme.Base),
	}
	m.btnCancel.Margin = layout.Inset{Right: values.MarginPadding8}
	m.btnConfirm.SetEnabled(m.missing() == 0)
	return m
}

// missing is what the coin's balance lacks for the extra bonds. The renewal's
// reserve does not count: it is for the bond already held.
func (m *extraBondModal) missing() uint64 {
	if m.coin.Available >= m.needs {
		return 0
	}
	return m.needs - m.coin.Available
}

func (m *extraBondModal) OnResume()  {}
func (m *extraBondModal) OnDismiss() {}

func (m *extraBondModal) Handle(gtx C) {
	m.mu.Lock()
	busy := m.busy
	m.mu.Unlock()
	if m.link.Clicked(gtx) && !busy {
		m.Dismiss()
		m.receive(m.coin.Symbol)
		return
	}
	if m.btnConfirm.Clicked(gtx) && !busy && m.missing() == 0 {
		m.mu.Lock()
		m.busy, m.err = true, ""
		m.mu.Unlock()
		go func() {
			err := m.confirm()
			m.mu.Lock()
			m.busy = false
			if err != nil {
				m.err = bondErrLine(err)
			}
			m.mu.Unlock()
			if err == nil {
				m.Dismiss()
				return
			}
			if w := m.ParentWindow(); w != nil {
				w.Reload()
			}
		}()
	}
	if (m.btnCancel.Clicked(gtx) || m.Modal.BackdropClicked(gtx, true)) && !busy {
		m.Dismiss()
	}
}

// rows are the dialog's amounts: the extra bonds, the account's own when core
// posts it with them, the balance they need and, when it is short, the
// balance available.
func (m *extraBondModal) rows() [][2]string {
	amt := func(atoms uint64) string { return coinAmount(atoms, m.coin.Symbol) }
	rows := [][2]string{{values.String(values.StrExtraBonds), fmt.Sprintf("%d × %s", m.st.ExtraBonds(), amt(m.coin.Amount))}}
	if m.st.OwnDue > 0 {
		rows = append(rows, [2]string{values.String(values.StrBond), fmt.Sprintf("%d × %s", m.st.OwnDue, amt(m.coin.Amount))})
	}
	rows = append(rows, [2]string{values.String(values.StrBalanceNeeded), amt(m.needs)})
	if m.missing() > 0 {
		rows = append(rows, [2]string{values.String(values.StrAvailableFunds), amt(m.coin.Available)})
	}
	return rows
}

func (m *extraBondModal) Layout(gtx C) D {
	m.mu.Lock()
	busy, errText := m.busy, m.err
	m.mu.Unlock()
	title := m.Theme.H6(values.String(values.StrExtraBond))
	title.Font.Weight = font.SemiBold
	w := []layout.Widget{title.Layout, m.Theme.Body2(values.StringF(values.StrExtraBondBody, m.st.Penalties)).Layout}
	for _, r := range m.rows() {
		w = append(w, func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Flexed(1, m.Theme.Body2(r[0]).Layout),
				layout.Rigid(m.Theme.Body2(r[1]).Layout),
			)
		})
	}
	w = append(w, m.Theme.Body2(values.StringF(values.StrExtraBondStays, m.st.Penalties)).Layout)
	if m.st.TargetTier == 0 {
		w = append(w, m.Theme.Body2(values.String(values.StrRenewalTurnsOn)).Layout)
	}
	if m.missing() > 0 {
		errText = values.String(values.StrNotEnoughAvailable)
	}
	if errText != "" {
		e := m.Theme.Body2(errText)
		e.Color = m.Theme.Color.Danger
		w = append(w, e.Layout)
	}
	if m.missing() > 0 {
		w = append(w, depositLine(m.Theme, m.st, m.coin, m.missing(), values.StrSendVARFirst, m.link))
	}
	w = append(w, func(gtx C) D {
		return layout.E.Layout(gtx, func(gtx C) D {
			if busy {
				return m.loader.Layout(gtx)
			}
			return layout.Flex{}.Layout(gtx, layout.Rigid(m.btnCancel.Layout), layout.Rigid(m.btnConfirm.Layout))
		})
	})
	return m.Modal.Layout(gtx, w)
}
