//go:build !android && !ios

package libwallet

import (
	"strings"
	"time"

	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"
)

// ActiveMatches lists the running DEX client's active matches; none with
// trading off or not logged in, when no swap progresses anyway. It never
// starts a client and never waits on one starting or stopping.
func (mgr *AssetsManager) ActiveMatches() []ActiveMatch {
	// shortcut: a client busy starting or stopping counts as none; stopCore
	// holds the lock until the client exits, which a quit must not wait on.
	if !mgr.dex.mu.TryLock() {
		return nil
	}
	c := mgr.dex.core
	mgr.dex.mu.Unlock()
	if c == nil || !c.Active() {
		return nil
	}
	// Logged in, core lists its orders from memory, with no error.
	orders, _, err := c.ActiveOrders()
	if err != nil {
		log.Errorf("Reading the DEX's active orders: %v", err)
		return nil
	}
	return activeMatchRows(dexNets[mgr.NetType()], orders)
}

func activeMatchRows(net dex.Network, orders map[string][]*core.Order) (rows []ActiveMatch) {
	for _, ords := range orders {
		for _, o := range ords {
			for _, m := range o.Matches {
				if !m.Active || m.IsCancel {
					continue
				}
				rows = append(rows, ActiveMatch{
					Base:       strings.ToUpper(o.BaseSymbol),
					Quote:      strings.ToUpper(o.QuoteSymbol),
					Limit:      o.Type == order.LimitOrderType,
					Sell:       o.Sell,
					Qty:        m.Qty,
					RedeemBy:   redeemBy(net, m.Side, m.Stamp),
					OwnStepDue: ownStepDue(m),
				})
			}
		}
	}
	return rows
}

// redeemBy is the redeem deadline Orders shows, from the match time: for a
// maker the taker's lock time less core's redeem margin of 1/8 of it, for a
// taker the maker's lock time.
func redeemBy(net dex.Network, side order.MatchSide, stamp uint64) time.Time {
	matched := time.UnixMilli(int64(stamp)).UTC()
	if side == order.Maker {
		taker := dex.LockTimeTaker(net)
		return matched.Add(taker - taker/8)
	}
	return matched.Add(dex.LockTimeMaker(net))
}

// ownStepDue is whether the match waits on the user's own swap or redeem,
// the step whose delay past the server's broadcast timeout draws a strike.
// A revoked match draws none.
func ownStepDue(m *core.Match) bool {
	if m.Revoked {
		return false
	}
	if m.Side == order.Maker {
		return m.Status == order.NewlyMatched || m.Status == order.TakerSwapCast
	}
	return m.Status == order.MakerSwapCast || m.Status == order.MakerRedeemed
}
