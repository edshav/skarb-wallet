package dcr

import (
	"github.com/monetarium/monetarium-node/cointype"
)

// TradingGuard is asked before Skarb spends from one of the wallet's
// accounts, and refuses what trading forbids. The assets manager sets it on
// every wallet it loads; it reads trading's state at each call.
type TradingGuard interface {
	// CheckSend is asked before a send from account, with its coin type and,
	// for VAR, its amount and fee together in atoms.
	CheckSend(account uint32, coinType cointype.CoinType, atoms int64) error
	// CheckTickets is asked before a ticket purchase from account.
	CheckTickets(account uint32) error
}

// SetTradingGuard sets the wallet's trading guard; call it before the wallet
// is in use.
func (asset *Asset) SetTradingGuard(g TradingGuard) {
	asset.tradingGuard = g
}

func (asset *Asset) checkTickets(account uint32) error {
	if asset.tradingGuard == nil {
		return nil
	}
	return asset.tradingGuard.CheckTickets(account)
}
