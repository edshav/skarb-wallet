package libwallet

import "time"

// ActiveMatch is a DEX match still in progress, for the warning shown before
// a quit, a sync off or a network switch would leave it waiting.
type ActiveMatch struct {
	Base, Quote string // the market's coins, as VAR and BTC
	Limit       bool   // a limit order's match, else a market order's
	Sell        bool
	Qty         uint64    // atoms of the base coin
	RedeemBy    time.Time // by when Skarb must redeem the counterparty's contract
	// OwnStepDue is whether the user's own swap or redeem is the next step:
	// a quit now can fail the match and draw a strike.
	OwnStepDue bool
}
