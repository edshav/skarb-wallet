//go:build !android && !ios

package libwallet

import (
	"math"
	"strings"
	"time"

	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
)

const (
	// maxBondedBonds is core's own cap on the bonds held at a time, for each
	// tier and each penalty covered.
	maxBondedBonds = 4
	// penaltyNotes is how many of core's last notifications are searched for
	// the last penalty.
	penaltyNotes = 500
	// maxBondAtoms is a million coins: a server's bond amount above it is not
	// offered. A cap for thousands of penalties can still overflow a uint64;
	// core refuses that amount first (UpdateBondOptions' "too large").
	maxBondAtoms = 1e14
)

// bondCoins are the coins a bond can be paid in: VAR and core's native coins.
var bondCoins = append([]uint32{mon.BipID}, nativeWallets...)

func bondCoinID(symbol string) (uint32, error) {
	for _, id := range bondCoins {
		if coinSymbol(id) == symbol {
			return id, nil
		}
	}
	return 0, ErrTradingNotAvailable
}

// TradingBondStatus reads the VARDEX account's bonds and bond settings from
// core.
func (mgr *AssetsManager) TradingBondStatus() (*BondStatus, error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	x, err := c.Exchange(vardexHosts[mgr.NetType()])
	if err != nil { // no connection: the server was out of reach at the login
		return &BondStatus{}, nil
	}
	st := bondStatus(x, dexNets[mgr.NetType()], func(id uint32) (*core.WalletBalance, uint64, error) {
		if notOpened(c.WalletState(id)) { // the fee buffer's read would connect it
			return nil, 0, ErrTradingNotRunning
		}
		buffer, err := c.BondsFeeBuffer(id)
		if err != nil {
			return nil, 0, err
		}
		bal, err := c.AssetBalance(id)
		return bal, buffer, err
	})
	if st.TradingAccount, err = mgr.tradingAccountLabel(); err != nil {
		return nil, err
	}
	if st.Suspended() {
		notes, _, err := c.Notifications(penaltyNotes)
		if err != nil {
			return nil, err
		}
		st.LastPenalty = lastPenalty(notes)
	}
	return st, nil
}

// tradingAccountLabel is the name of the account trading runs on.
func (mgr *AssetsManager) tradingAccountLabel() (string, error) {
	w, ok := mgr.WalletWithID(mgr.TradingWalletID()).(*dcr.Asset)
	if !ok {
		return "", ErrTradingNotRunning
	}
	acct, err := tradingGuard{mgr: mgr, w: w}.tradingAccount()
	if err != nil {
		return "", err
	}
	return w.AccountName(acct)
}

// bondStatus maps core's view of the server to BondStatus; funds reads a
// coin's balance and its fee buffer.
func bondStatus(x *core.Exchange, net dex.Network, funds func(uint32) (*core.WalletBalance, uint64, error)) *BondStatus {
	st := &BondStatus{
		ServerKnown: len(x.Assets) > 0,
		Account:     !x.ViewOnly,
		Disabled:    x.Disabled,
	}
	if !st.ServerKnown {
		return st
	}
	auth := x.Auth
	st.BondedTier, st.EffectiveTier = auth.Rep.BondedTier, auth.EffectiveTier
	st.Penalties, st.Score = auth.Rep.Penalties, auth.Rep.Score
	st.TargetTier, st.PenaltyComps, st.MaxBonded = auth.TargetTier, auth.PenaltyComps, auth.MaxBondedAmt
	st.Coin = coinSymbol(auth.BondAssetID)
	st.Due, st.OwnDue = bondsDue(&auth)
	st.ExtraHeld = max(0, strongBonds(&auth)-max(1, int64(auth.TargetTier)))
	st.BondExpiry = time.Duration(x.BondExpiry) * time.Second
	st.Lifetime = core.MinBondLifetime(net, int64(x.BondExpiry))
	for _, b := range auth.LiveBonds {
		st.Live = append(st.Live, tradingBond(b))
	}
	for _, b := range auth.ExpiredBonds {
		st.Expired = append(st.Expired, tradingBond(b))
	}
	for _, b := range auth.PendingBonds {
		p := PendingBond{Symbol: coinSymbol(b.AssetID), Confs: b.Confs}
		if a := x.BondAssets[dex.BipIDSymbol(b.AssetID)]; a != nil {
			p.Required = a.Confs
		}
		st.Pending = append(st.Pending, p)
	}
	for _, id := range bondCoins {
		a := x.BondAssets[dex.BipIDSymbol(id)]
		// Core derives a bond's refund key from the server's ID: another
		// coin's would leave the bond without its refund.
		if a == nil || a.ID != id || a.Amt == 0 || a.Amt > maxBondAtoms {
			continue
		}
		ch := BondChoice{Symbol: coinSymbol(id), Amount: a.Amt}
		ch.Bonded, ch.Held = bonded(x, a)
		if bal, buffer, err := funds(id); err != nil || bal.Balance == nil {
			ch.Unread = true
		} else {
			ch.FeeBuffer, ch.Available, ch.Reserved = buffer, bal.Available, bal.BondReserves
		}
		st.Choices = append(st.Choices, ch)
	}
	return st
}

// bonded is how much core counts as held in bonds with a's coin the one they
// renew in: that coin's own, or every bond at a's amount, whichever is more;
// and held, the coin's own. Core gives no amount for the pending ones, so those
// count at a's. Every strength is the server's word, a prepaid bond's only that.
// A bond core found no key of is not counted as the coin's own: a server can
// name any bond on chain as the account's, at its real amount.
func bonded(x *core.Exchange, a *core.BondAsset) (count, held uint64) {
	// shortcut: a pending bond made before the server lowered its amount
	// counts low, so the cap can leave renewal no room until it is refunded;
	// count its real amount if core's Exchange ever gives one.
	pending := uint64(x.Auth.PendingStrength) * a.Amt
	own, all := pending, pending+uint64(x.Auth.LiveStrength)*a.Amt
	for _, b := range x.Auth.LiveBonds {
		if b.AssetID == a.ID && b.KeyIndex != math.MaxUint32 {
			own += b.Amount
		}
	}
	for _, b := range x.Auth.ExpiredBonds {
		if b.AssetID == a.ID && b.KeyIndex != math.MaxUint32 {
			own += b.Amount
		}
		strength := uint64(b.Strength)
		if of := x.BondAssets[dex.BipIDSymbol(b.AssetID)]; strength == 0 && of != nil && of.Amt > 0 { // a bond from before strengths
			strength = b.Amount / of.Amt
		}
		all += strength * a.Amt
	}
	return max(own, all), own
}

// bondCap is the limit given core on what it holds in bonds at a time, for
// renewal in c: 4 bonds for each of the tier and the penalties covered; or
// what the coin's own bonds hold and one for each, as bonds made before the
// server lowered its amount could fill the first and stop the renewal. Held,
// not Bonded: a server inflating its strengths would lift the limit that
// stops a later raise of its amount.
func bondCap(c *BondChoice, tier uint64, penalties uint16) *uint64 {
	bonds := max(1, tier) + uint64(penalties)
	limit := max(maxBondedBonds*bonds*c.Amount, c.Held+bonds*c.Amount)
	return &limit
}

// strongBonds is how many bonds are live or pending and not about to expire.
func strongBonds(auth *core.ExchangeAuth) int64 {
	return auth.LiveStrength + auth.PendingStrength - auth.WeakStrength
}

// bondsDue counts the bonds core's renewal has yet to post, as core itself
// does (bondStateOfDEX): those the target tier lacks, and the penalties
// covered, less the bonds past the target tier. With renewal off the target
// is tier 1, which turning it on sets.
func bondsDue(auth *core.ExchangeAuth) (due, own int64) {
	past := strongBonds(auth) - max(1, int64(auth.TargetTier))
	penalized := auth.LiveStrength - auth.Rep.EffectiveTier()
	own = max(0, -past)
	return own + max(0, min(penalized, int64(auth.PenaltyComps)-max(0, past))), own
}

// lastPenalty is the newest penalty among core's notifications, newest first.
// Its rule is read from the text, the only place core keeps it.
func lastPenalty(notes []*db.Notification) *Penalty {
	for _, n := range notes {
		if n.TopicID != core.TopicPenalized {
			continue
		}
		p := &Penalty{Time: time.UnixMilli(int64(n.TimeStamp))}
		if _, rest, ok := strings.Cut(n.DetailText, "last broken rule: "); ok {
			p.Rule, _, _ = strings.Cut(rest, "\n")
		}
		return p
	}
	return nil
}

// PostFirstBond posts the account's first bond, atoms of the coin, renewal
// on; core checks the startup passphrase, its app password. It posts nothing
// for an account that turns out to exist: a second post, or an account core
// found since the page read it. One core's own lookup finds paid gets renewal
// on in the coin picked, with the cap: core then posts one bond of that coin
// only if the bonds it found do not hold the tier. A turn-on running, or one
// cut short that a start finishes, refuses it with ErrTradingTurningOn.
func (mgr *AssetsManager) PostFirstBond(symbol string, atoms uint64, startupPass string) error {
	id, err := bondCoinID(symbol)
	if err != nil {
		return err
	}
	// Core does not refuse a second first bond: one at a time, each on a
	// status read after the one before.
	mgr.firstBond.Lock()
	defer mgr.firstBond.Unlock()
	// A turn-on, or a start finishing one, looks the account up too, which must
	// not run beside the post's own lookup. Each starts a core of its own and
	// holds this lock until its lookup is done, so none starts on c later. Not
	// held through the post: a quit waits for this lock.
	if !mgr.dex.turnOn.TryLock() {
		return ErrTradingTurningOn
	}
	c := mgr.runningCore()
	mgr.dex.turnOn.Unlock()
	if c == nil {
		return ErrTradingNotRunning
	}
	st, err := mgr.TradingBondStatus()
	if err != nil {
		return err
	}
	if st.Account || !st.NoBond() {
		return nil
	}
	if err := firstBondRefusal(st, symbol, atoms); err != nil {
		return err
	}
	res, err := c.PostBond(&core.PostBondForm{
		Addr:    vardexHosts[mgr.NetType()],
		AppPass: []byte(startupPass),
		Asset:   &id,
		Bond:    atoms,
	})
	if err != nil || res == nil || res.BondID != "" {
		return bondRefusal(err)
	}
	// PostBond's own discovery found the account paid: it posted no bond, left
	// renewal off and the bond coin as the server reported none, BTC's ID 0.
	// Renewal goes on in the coin picked, as for an account Skarb's discovery
	// finds; core is logged in, as discovery is.
	st, ch, err := mgr.bondChoice(symbol, atoms)
	if err != nil {
		return err
	}
	form, err := renewalForm(st, ch)
	if err != nil {
		return err
	}
	return mgr.updateBondOptions(form)
}

// firstBondRefusal checks a first bond against the account's status. The
// balance is checked here, as core skips its own check on a connection it
// already holds.
func firstBondRefusal(st *BondStatus, symbol string, atoms uint64) error {
	if !st.ServerKnown {
		return ErrTradingNoServer
	}
	c := st.Choice(symbol)
	if c == nil || c.Amount != atoms {
		return ErrTradingBondAmount
	}
	if c.Unread {
		return ErrTradingBalanceUnread
	}
	if st.Missing(c) > 0 {
		return ErrTradingInsufficientFunds
	}
	return nil
}

// SetBondRenewal turns bond renewal on, in the coin at atoms a bond, or off.
// Core posts the bond an account without one needs once renewal is on.
func (mgr *AssetsManager) SetBondRenewal(on bool, symbol string, atoms uint64) error {
	var st *BondStatus
	var c *BondChoice
	var err error
	if on {
		if st, c, err = mgr.bondChoice(symbol, atoms); err != nil {
			return err
		}
	}
	form, err := renewalForm(st, c)
	if err != nil {
		return err
	}
	return mgr.updateBondOptions(form)
}

// renewalForm is core's form for SetBondRenewal, off with c nil. Off names no
// coin: core then needs neither the server's config nor funds.
func renewalForm(st *BondStatus, c *BondChoice) (*core.BondOptionsForm, error) {
	var tier uint64
	if c == nil {
		return &core.BondOptionsForm{TargetTier: &tier}, nil
	}
	tier = 1
	form, err := bondCoinForm(st, c)
	if err != nil {
		return nil, err
	}
	form.TargetTier = &tier
	return form, nil
}

// SetBondCoin sets the coin of the next renewal, at atoms a bond; bonds
// posted stay. Core posts one that is due at once.
func (mgr *AssetsManager) SetBondCoin(symbol string, atoms uint64) error {
	st, c, err := mgr.bondChoice(symbol, atoms)
	if err != nil {
		return err
	}
	form, err := bondCoinForm(st, c)
	if err != nil {
		return err
	}
	return mgr.updateBondOptions(form)
}

// bondChoice is the choice of a coin, refused when its bond is no longer
// atoms.
func (mgr *AssetsManager) bondChoice(symbol string, atoms uint64) (*BondStatus, *BondChoice, error) {
	st, err := mgr.TradingBondStatus()
	if err != nil {
		return nil, nil, err
	}
	c := st.Choice(symbol)
	if c == nil || c.Amount != atoms {
		return nil, nil, ErrTradingBondAmount
	}
	return st, c, nil
}

// bondCoinForm is core's form for renewal in c, with its cap, which core
// would set too low for bonds of an older, higher amount.
func bondCoinForm(st *BondStatus, c *BondChoice) (*core.BondOptionsForm, error) {
	id, err := bondCoinID(c.Symbol)
	if err != nil {
		return nil, err
	}
	return &core.BondOptionsForm{BondAssetID: &id, MaxBondedAmt: bondCap(c, st.TargetTier, st.PenaltyComps)}, nil
}

// CoverPenalties has core post an extra bond of atoms in symbol for each of
// up to penalties penalties, and renew it while the server reports them; 0
// stops it. It turns a turned-off renewal on, as core posts nothing without
// one. It is refused when symbol is no longer the bond coin.
func (mgr *AssetsManager) CoverPenalties(penalties uint16, symbol string, atoms uint64) error {
	if penalties == 0 {
		return mgr.updateBondOptions(extraBondForm(0, 0, nil))
	}
	st, c, err := mgr.bondChoice(symbol, atoms)
	if err != nil {
		return err
	}
	if st.Coin != symbol {
		return ErrTradingBondAmount
	}
	return mgr.updateBondOptions(extraBondForm(st.TargetTier, penalties, c))
}

// extraBondForm is core's form for CoverPenalties. The cap goes with it: core
// keeps its own when only the penalties covered rise. For 0 penalties none
// goes: core lowers its own, and one sent could raise it.
func extraBondForm(tier uint64, penalties uint16, c *BondChoice) *core.BondOptionsForm {
	form := &core.BondOptionsForm{PenaltyComps: &penalties}
	if penalties == 0 {
		return form
	}
	if tier == 0 {
		tier = 1
		form.TargetTier = &tier
	}
	form.MaxBondedAmt = bondCap(c, tier, penalties)
	return form
}

func (mgr *AssetsManager) updateBondOptions(form *core.BondOptionsForm) error {
	c := mgr.runningCore()
	if c == nil {
		return ErrTradingNotRunning
	}
	form.Host = vardexHosts[mgr.NetType()]
	return bondRefusal(c.UpdateBondOptions(form))
}

// SetVARDEXAccountDisabled disables or enables the VARDEX account; core
// checks the startup passphrase. An enable that fails leaves the account
// logged out until Skarb restarts.
func (mgr *AssetsManager) SetVARDEXAccountDisabled(disabled bool, startupPass string) error {
	c := mgr.runningCore()
	if c == nil {
		return ErrTradingNotRunning
	}
	return bondRefusal(c.ToggleAccountStatus([]byte(startupPass), vardexHosts[mgr.NetType()], disabled))
}

// bondRefusal reads core's refusals the Bond page has its own text for.
func bondRefusal(err error) error {
	if err == nil {
		return nil
	}
	// shortcut: matched by core's wording, as core has no error values for
	// these.
	switch msg := err.Error(); {
	case strings.Contains(msg, "login or register first"):
		return ErrTradingNotLoggedIn
	case strings.Contains(msg, "with active orders"):
		return ErrTradingActiveOrder
	case strings.HasPrefix(msg, "insufficient funds"), strings.Contains(msg, "insufficient available balance"):
		return ErrTradingInsufficientFunds
	}
	return err
}
