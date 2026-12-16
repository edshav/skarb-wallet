package libwallet

import (
	"errors"
	"time"
)

var (
	// ErrTradingActiveOrder refuses disabling the VARDEX account while an
	// order is active.
	ErrTradingActiveOrder = errors.New("trading_active_order")
	// ErrTradingNotLoggedIn refuses a change of the renewal settings other
	// than off: the server has not accepted this run's login.
	ErrTradingNotLoggedIn = errors.New("trading_not_logged_in")
	// ErrTradingBondAmount refuses a bond at another amount than the server
	// now asks, or an extra bond in a coin that is no longer the bond coin.
	ErrTradingBondAmount = errors.New("trading_bond_amount")
	// ErrTradingBalanceUnread refuses a bond while the coin's balance is not
	// known.
	ErrTradingBalanceUnread = errors.New("trading_balance_unread")
)

// BondStatus is the VARDEX account's bonds and bond settings, as the Bond
// page shows them. Amounts are in atoms.
type BondStatus struct {
	// ServerKnown: core holds the server's config. Without it only Account
	// and Disabled are set.
	ServerKnown bool
	Account     bool // false before the first bond
	Disabled    bool

	BondedTier, EffectiveTier int64
	Penalties                 uint16
	Score                     int32
	LastPenalty               *Penalty // read only for a suspended account

	TargetTier   uint64 // 0: renewal is off
	PenaltyComps uint16 // the penalties core covers with extra bonds
	Coin         string // the coin of the next renewal
	MaxBonded    uint64 // core's limit on what it holds in bonds, 0 for none

	Live, Expired []TradingBond
	Pending       []PendingBond
	// Due is how many bonds core posts at once for the settings above while
	// renewal is on, or as soon as it is turned on; OwnDue is those of them
	// not for penalties.
	Due, OwnDue int64
	// ExtraHeld is how many bonds past the account's own are live or pending
	// and not about to expire: extra bonds posted for penalties.
	ExtraHeld int64

	Choices []BondChoice
	// TradingAccount is the trading account's name, which pays a VAR bond.
	TradingAccount string
	// BondExpiry: a bond expires on the server this long before its refund.
	BondExpiry time.Duration
	// Lifetime is a new bond's, from its posting to its refund.
	Lifetime time.Duration
}

// Penalty is the server's last penalty notice.
type Penalty struct {
	Rule string
	Time time.Time
}

// PendingBond is a bond waiting for its confirmations.
type PendingBond struct {
	Symbol          string
	Confs, Required uint32
}

// BondChoice is a coin the server takes a bond in.
type BondChoice struct {
	Symbol    string
	Amount    uint64 // one bond
	FeeBuffer uint64 // core's, for the fees of a bond and its renewal
	Available uint64 // spendable, apart from Reserved
	Reserved  uint64 // set aside for the renewal
	// Bonded is how much core counts as held in bonds, were they to renew in
	// this coin. It trusts the server's bond strengths.
	Bonded uint64
	// Held is what this coin's own bonds lock by their real amounts, the
	// pending ones at Amount: the part of Bonded the server cannot inflate.
	Held uint64
	// Unread: core did not read the coin's wallet, so the fee buffer and the
	// balance are not known.
	Unread bool
}

// Needs is the balance n bonds take: each twice, as core holds back the
// renewal's, plus the fee buffer.
func (c *BondChoice) Needs(n uint64) uint64 { return 2*n*c.Amount + c.FeeBuffer }

// Choice is the choice of a coin, nil when the server takes no bond in it.
func (s *BondStatus) Choice(symbol string) *BondChoice {
	for i := range s.Choices {
		if s.Choices[i].Symbol == symbol {
			return &s.Choices[i]
		}
	}
	return nil
}

// NoBond: no bond is held or on its way.
func (s *BondStatus) NoBond() bool {
	return len(s.Live)+len(s.Pending)+len(s.Expired) == 0
}

// AwaitsFirst: the only bond is waiting for its confirmations. Core is not
// logged in to the server before them and refuses every change but renewal off.
func (s *BondStatus) AwaitsFirst() bool {
	return len(s.Pending) > 0 && len(s.Live)+len(s.Expired) == 0
}

// NextBonds is how many bonds core posts next: those due, or the next
// renewal's.
func (s *BondStatus) NextBonds() uint64 { return uint64(max(1, s.Due)) }

// Suspended: penalties took the effective tier below 1, so the server takes
// no order.
func (s *BondStatus) Suspended() bool {
	return s.Account && !s.Disabled && s.Penalties > 0 && s.EffectiveTier < 1
}

// ExtraBonds is how many extra bonds the penalties still lack.
func (s *BondStatus) ExtraBonds() uint64 {
	return uint64(max(0, int64(s.Penalties)-s.ExtraHeld))
}

// ExtraBond is the choice the extra bonds are posted in and the balance they
// need, with the account's own bond if it is due, and its renewal if that is
// off, as the extra bond turns it on. ok is false with none to post or that coin's wallet not read.
func (s *BondStatus) ExtraBond() (c *BondChoice, needs uint64, ok bool) {
	c = s.Choice(s.Coin)
	if c == nil || c.Unread || s.ExtraBonds() == 0 {
		return c, 0, false
	}
	needs = c.Needs(s.ExtraBonds()) + uint64(s.OwnDue)*c.Amount
	if s.TargetTier == 0 {
		needs += c.Amount
	}
	return c, needs, true
}

// Missing is how much of the choice's coin is lacking for the next bonds in
// it; 0 for an unread balance.
func (s *BondStatus) Missing(c *BondChoice) uint64 {
	needs, have := c.Needs(s.NextBonds()), c.Available+c.Reserved
	if c.Unread || have >= needs {
		return 0
	}
	return needs - have
}

// RenewalShort is the coin core cannot post the next bond in for lack of
// funds, with what that bond needs; nil when no bond is due or it is funded.
// Core itself only logs it. The fee buffer is in what the bond needs, but a
// balance short of it alone is not named: core may still post.
func (s *BondStatus) RenewalShort() (c *BondChoice, needs uint64) {
	if !s.Account || s.Disabled || s.TargetTier == 0 || s.Due <= 0 {
		return nil, 0
	}
	c = s.Choice(s.Coin)
	if c == nil || c.Unread {
		return nil, 0
	}
	if c.Available+c.Reserved > uint64(s.Due)*c.Amount {
		return nil, 0
	}
	return c, uint64(s.Due)*c.Amount + c.FeeBuffer
}

// RenewalCapped is the bond coin when core's limit on what it holds in bonds
// leaves renewal no room for the bonds due (none when none are), as core
// counts it: a limit set before the server raised its amount, under which core
// posts fewer or none until SetBondCoin sends it again.
func (s *BondStatus) RenewalCapped() *BondChoice {
	if !s.Account || s.Disabled || s.TargetTier == 0 || s.MaxBonded == 0 {
		return nil
	}
	c := s.Choice(s.Coin)
	if c == nil {
		return nil
	}
	left := s.MaxBonded - min(c.Bonded, s.MaxBonded)
	if left/c.Amount >= uint64(s.Due) {
		return nil
	}
	return c
}
