//go:build !android && !ios

package libwallet

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/server/account"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// bondExchange is core's view of a server that takes bonds in VAR, BTC and
// LTC, with one live VAR bond of an account at tier 1.
func bondExchange() *core.Exchange {
	asset := func(id uint32, amt uint64, confs uint32) *core.BondAsset {
		return &core.BondAsset{ID: id, Amt: amt, Confs: confs}
	}
	return &core.Exchange{
		Assets:     map[uint32]*dex.Asset{mon.BipID: {}},
		BondExpiry: 1000,
		BondAssets: map[string]*core.BondAsset{
			dex.BipIDSymbol(mon.BipID): asset(mon.BipID, 10e8, 2),
			dex.BipIDSymbol(btc.BipID): asset(btc.BipID, 30_000, 1),
			dex.BipIDSymbol(ltc.BipID): asset(ltc.BipID, 2_500_000, 3),
		},
		Auth: core.ExchangeAuth{
			Rep:           account.Reputation{BondedTier: 1, Score: 5},
			EffectiveTier: 1,
			BondAssetID:   mon.BipID,
			TargetTier:    1,
			LiveStrength:  1,
			LiveBonds:     []*db.Bond{{AssetID: mon.BipID, Amount: 10e8, LockTime: 9000}},
		},
	}
}

// fundsOf gives each coin 100 times its ID plus 7 of balance, and a fee
// buffer of its ID plus 5; LTC's wallet is not read.
func fundsOf(id uint32) (*core.WalletBalance, uint64, error) {
	if id == ltc.BipID {
		return nil, 0, errors.New("not connected")
	}
	return &core.WalletBalance{Balance: &db.Balance{Balance: asset.Balance{Available: uint64(id)*100 + 7, BondReserves: 3}}}, uint64(id) + 5, nil
}

// TestBondChoices: each coin the server sets a bond amount for, VAR first,
// with that amount and the balance it needs: twice the amount plus core's fee
// buffer. BTC, whose ID is 0, is a coin like the others.
func TestBondChoices(t *testing.T) {
	x := bondExchange()
	st := bondStatus(x, dex.Simnet, fundsOf)
	want := []BondChoice{
		{Symbol: "VAR", Amount: 10e8, FeeBuffer: mon.BipID + 5, Available: mon.BipID*100 + 7, Reserved: 3, Bonded: 10e8, Held: 10e8},
		{Symbol: "BTC", Amount: 30_000, FeeBuffer: 5, Available: 7, Reserved: 3, Bonded: 30_000},
		{Symbol: "LTC", Amount: 2_500_000, Unread: true, Bonded: 2_500_000},
	}
	if !reflect.DeepEqual(st.Choices, want) {
		t.Errorf("choices %+v, want %+v", st.Choices, want)
	}
	if m := st.Missing(st.Choice("LTC")); m != 0 {
		t.Errorf("LTC's balance unread: %d missing, want 0", m)
	}
	if got, want := st.Choice("BTC").Needs(1), uint64(60_005); got != want {
		t.Errorf("a BTC bond needs %d, want %d", got, want)
	}
	if got, want := st.Choice("BTC").Needs(3), uint64(180_005); got != want {
		t.Errorf("three BTC bonds need %d, want %d", got, want)
	}
	for name, change := range map[string]func(ltcBond *core.BondAsset){
		"no amount":         func(a *core.BondAsset) { a.Amt = 0 },
		"BTC's ID":          func(a *core.BondAsset) { a.ID = btc.BipID },
		"an absurd amount":  func(a *core.BondAsset) { a.Amt = 1<<63 + 5 },
		"not in the config": func(*core.BondAsset) { delete(x.BondAssets, dex.BipIDSymbol(ltc.BipID)) },
	} {
		x = bondExchange()
		change(x.BondAssets[dex.BipIDSymbol(ltc.BipID)])
		if st := bondStatus(x, dex.Simnet, fundsOf); len(st.Choices) != 2 || st.Choice("LTC") != nil {
			t.Errorf("LTC with %s: choices %+v, want VAR and BTC", name, st.Choices)
		}
	}
}

// TestBondStatus: core's account, its bonds and settings as the page reads
// them, and the states core holds less in.
func TestBondStatus(t *testing.T) {
	x := bondExchange()
	x.Auth.PenaltyComps = 2
	x.Auth.Rep.Penalties = 1
	x.Auth.EffectiveTier = 0
	x.Auth.BondAssetID = btc.BipID
	x.Auth.ExpiredBonds = []*db.Bond{{AssetID: ltc.BipID, Amount: 2_500_000, LockTime: 4000}}
	x.Auth.PendingBonds = []*core.PendingBondState{{AssetID: ltc.BipID, Confs: 1}}
	st := bondStatus(x, dex.Simnet, fundsOf)
	st.Choices = nil
	want := &BondStatus{
		ServerKnown: true, Account: true,
		BondedTier: 1, EffectiveTier: 0, Penalties: 1, Score: 5,
		TargetTier: 1, PenaltyComps: 2, Coin: "BTC", Due: 1, ExtraHeld: 0,
		Live:       []TradingBond{{Symbol: "VAR", Atoms: 10e8, RefundAfter: time.Unix(9000, 0)}},
		Expired:    []TradingBond{{Symbol: "LTC", Atoms: 2_500_000, RefundAfter: time.Unix(4000, 0)}},
		Pending:    []PendingBond{{Symbol: "LTC", Confs: 1, Required: 3}},
		BondExpiry: 1000 * time.Second,
		Lifetime:   core.MinBondLifetime(dex.Simnet, 1000),
	}
	if !reflect.DeepEqual(st, want) {
		t.Errorf("status %+v, want %+v", st, want)
	}

	viewOnly := &core.Exchange{ViewOnly: true, Assets: x.Assets, BondAssets: x.BondAssets}
	if st := bondStatus(viewOnly, dex.Simnet, fundsOf); !st.ServerKnown || st.Account || !st.NoBond() || st.Due != 1 || len(st.Choices) != 3 {
		t.Errorf("before the first bond: %+v", st)
	}
	noConfig := &core.Exchange{Disabled: true}
	if st := bondStatus(noConfig, dex.Simnet, fundsOf); !reflect.DeepEqual(st, &BondStatus{Account: true, Disabled: true}) {
		t.Errorf("disabled, no server config: %+v", st)
	}
}

// TestBondsDue against core's own count (bondStateOfDEX), with the extra
// bonds held: the target tier and the penalties covered, less the bonds not
// about to expire. With renewal off they are those turning it on posts, where
// core counts none.
func TestBondsDue(t *testing.T) {
	for _, c := range []struct {
		name                string
		target              uint64
		comps, penalties    uint16
		live, pending, weak int64
		due, held           int64
	}{
		{"renewal off", 0, 0, 0, 1, 0, 0, 0, 0},
		{"renewal off, none held", 0, 0, 0, 0, 0, 0, 1, 0},
		{"renewal off, the bond about to expire", 0, 0, 0, 1, 0, 1, 1, 0},
		{"renewal off, a penalty covered", 0, 1, 1, 1, 0, 0, 1, 0},
		{"renewal off, an extra bond held", 0, 1, 1, 2, 0, 0, 0, 1},
		{"funded", 1, 0, 0, 1, 0, 0, 0, 0},
		{"the bond about to expire", 1, 0, 0, 1, 0, 1, 1, 0},
		{"its renewal pending", 1, 0, 0, 1, 1, 1, 0, 0},
		{"none held", 1, 0, 0, 0, 0, 0, 1, 0},
		{"none held, two penalties covered", 1, 2, 2, 0, 0, 0, 3, 0},
		{"a penalty not covered", 1, 0, 1, 1, 0, 0, 0, 0},
		{"a penalty covered", 1, 1, 1, 1, 0, 0, 1, 0},
		{"its extra bond pending", 1, 1, 1, 1, 1, 0, 0, 1},
		{"its extra bond live", 1, 1, 1, 2, 0, 0, 0, 1},
		{"the cover past the penalties", 1, 3, 1, 1, 0, 0, 1, 0},
		{"two covered, one posted", 1, 2, 2, 2, 0, 0, 1, 1},
		{"the cover past the penalties, one posted", 1, 2, 1, 2, 0, 0, 1, 1},
		{"penalties cleared, the extra bond held", 1, 1, 0, 2, 0, 0, 0, 1},
	} {
		x := bondExchange()
		x.Auth.TargetTier, x.Auth.PenaltyComps = c.target, c.comps
		x.Auth.Rep = account.Reputation{BondedTier: c.live, Penalties: c.penalties}
		x.Auth.LiveStrength, x.Auth.PendingStrength, x.Auth.WeakStrength = c.live, c.pending, c.weak
		if st := bondStatus(x, dex.Simnet, fundsOf); st.Due != c.due || st.ExtraHeld != c.held {
			t.Errorf("%s: %d due, %d extra held, want %d and %d", c.name, st.Due, st.ExtraHeld, c.due, c.held)
		}
	}
}

// TestFirstBondRefusal: a first bond goes out only in a coin the server takes,
// at the amount shown, with the balance for it; the balance an account with
// covered penalties needs counts their bonds too.
func TestFirstBondRefusal(t *testing.T) {
	status := func(available uint64) *BondStatus {
		return &BondStatus{ServerKnown: true, Choices: []BondChoice{{Symbol: "BTC", Amount: 1000, FeeBuffer: 10, Available: available}}}
	}
	if err := firstBondRefusal(status(2010), "BTC", 1000); err != nil {
		t.Errorf("funded: %v", err)
	}
	if err := firstBondRefusal(status(2009), "BTC", 1000); !errors.Is(err, ErrTradingInsufficientFunds) {
		t.Errorf("one short: %v", err)
	}
	if err := firstBondRefusal(status(9000), "BTC", 2000); !errors.Is(err, ErrTradingBondAmount) {
		t.Errorf("the amount halved since it was shown: %v", err)
	}
	if err := firstBondRefusal(status(9000), "LTC", 1000); !errors.Is(err, ErrTradingBondAmount) {
		t.Errorf("a coin the server does not take: %v", err)
	}
	unread := status(0)
	unread.Choices[0].Unread = true
	if err := firstBondRefusal(unread, "BTC", 1000); !errors.Is(err, ErrTradingBalanceUnread) {
		t.Errorf("the balance not read: %v", err)
	}
	if err := firstBondRefusal(&BondStatus{}, "BTC", 1000); !errors.Is(err, ErrTradingNoServer) {
		t.Errorf("no server config: %v", err)
	}

	st := status(6009)
	st.Account, st.Due = true, 3
	if n, missing := st.NextBonds(), st.Missing(&st.Choices[0]); n != 3 || missing != 1 {
		t.Errorf("two penalties covered: %d bonds, %d missing, want 3 and 1", n, missing)
	}
	st.Due = 0
	if n := st.NextBonds(); n != 1 {
		t.Errorf("none due: %d bonds, want the next renewal's 1", n)
	}
}

// TestRenewalShort: the next bond is named only when one is due and the
// coin's balance, the renewal's reserve included, cannot pay it.
func TestRenewalShort(t *testing.T) {
	status := func(due int64, available, reserved uint64) *BondStatus {
		return &BondStatus{ServerKnown: true, Account: true, TargetTier: 1, Coin: "BTC", Due: due,
			Choices: []BondChoice{{Symbol: "BTC", Amount: 1000, FeeBuffer: 10, Available: available, Reserved: reserved}}}
	}
	if c, needs := status(1, 500, 500).RenewalShort(); c == nil || needs != 1010 {
		t.Errorf("1000 of 1010: %v %d, want BTC named with 1010", c, needs)
	}
	if c, needs := status(2, 1500, 0).RenewalShort(); c == nil || needs != 2010 {
		t.Errorf("two bonds due: %v %d, want 2010", c, needs)
	}
	if c, _ := status(1, 500, 501).RenewalShort(); c != nil {
		t.Error("short of the fee buffer alone, so core may still post: named")
	}
	if c, _ := status(0, 0, 0).RenewalShort(); c != nil {
		t.Error("none due: named")
	}
	off := status(1, 0, 0)
	off.Disabled = true
	if c, _ := off.RenewalShort(); c != nil {
		t.Error("account disabled: named")
	}
	off = status(1, 0, 0)
	off.TargetTier = 0
	if c, _ := off.RenewalShort(); c != nil {
		t.Error("renewal off: named")
	}
}

// TestExtraBondForm: the extra bond covers the account's penalties, raises
// core's cap to 4 bonds for each of the tier and the penalties, and sets the
// tier only when renewal is off. Back at 0 it leaves the cap to core, which
// only lowers it, and renewal as it is.
func TestExtraBondForm(t *testing.T) {
	one := uint64(1)
	for _, c := range []struct {
		tier      uint64
		penalties uint16
		wantTier  *uint64
		wantMax   uint64
	}{
		{1, 1, nil, 8000},
		{1, 2, nil, 12000},
		{0, 2, &one, 12000},
	} {
		f := extraBondForm(c.tier, c.penalties, &BondChoice{Amount: 1000})
		if f.PenaltyComps == nil || *f.PenaltyComps != c.penalties || f.MaxBondedAmt == nil || *f.MaxBondedAmt != c.wantMax ||
			!reflect.DeepEqual(f.TargetTier, c.wantTier) || f.BondAssetID != nil {
			t.Errorf("tier %d, %d penalties: form %+v", c.tier, c.penalties, f)
		}
	}
	none := uint16(0)
	if f := extraBondForm(1, 0, nil); !reflect.DeepEqual(f, &core.BondOptionsForm{PenaltyComps: &none}) {
		t.Errorf("back at 0: form %+v", f)
	}
}

// TestExtraBondNeeds: an extra bond for each penalty is counted as a first
// bond is, less those posted already, and with renewal off takes its bond
// too.
func TestExtraBondNeeds(t *testing.T) {
	st := &BondStatus{Coin: "VAR", TargetTier: 1, Penalties: 2, Choices: []BondChoice{{Symbol: "VAR", Amount: 1000, FeeBuffer: 10}}}
	if c, needs, ok := st.ExtraBond(); !ok || c.Symbol != "VAR" || needs != 4010 {
		t.Errorf("two penalties: %v %d %v, want 4010", c, needs, ok)
	}
	st.ExtraHeld = 1
	if _, needs, _ := st.ExtraBond(); needs != 2010 {
		t.Errorf("one posted already: needs %d, want 2010", needs)
	}
	st.ExtraHeld = 2
	if _, _, ok := st.ExtraBond(); ok {
		t.Error("both posted already: ok")
	}
	st.TargetTier, st.ExtraHeld = 0, 0
	if _, needs, _ := st.ExtraBond(); needs != 5010 {
		t.Errorf("renewal off: needs %d, want 5010", needs)
	}
	st.OwnDue = 1
	if _, needs, _ := st.ExtraBond(); needs != 6010 {
		t.Errorf("renewal off, no bond held: needs %d, want 6010", needs)
	}
	st.Choices[0].Unread = true
	if _, _, ok := st.ExtraBond(); ok {
		t.Error("balance not read: ok")
	}
}

func TestRenewalForm(t *testing.T) {
	st := &BondStatus{PenaltyComps: 1}
	on, err := renewalForm(st, &BondChoice{Symbol: "BTC", Amount: 1000, Bonded: 9000, Held: 9000})
	if err != nil || on.TargetTier == nil || *on.TargetTier != 1 || on.BondAssetID == nil || *on.BondAssetID != btc.BipID || *on.MaxBondedAmt != 11_000 {
		t.Errorf("on: %+v, %v", on, err)
	}
	// Off goes through with no server config only when it names no coin.
	off, err := renewalForm(nil, nil)
	if err != nil || *off.TargetTier != 0 || off.BondAssetID != nil || off.MaxBondedAmt != nil {
		t.Errorf("off: %+v, %v", off, err)
	}
}

// TestBondCap: the limit on what core holds in bonds leaves room for one for
// each of the tier and the penalties, whatever the server lowered its amount
// to since. It counts what the coin's own bonds hold, expired and pending ones
// too; core's count, other coins' bonds and the strengths the server reports
// (a prepaid bond's) included, does not lift it.
func TestBondCap(t *testing.T) {
	x := bondExchange()
	x.BondAssets[dex.BipIDSymbol(mon.BipID)].Amt = 2e8 // from 10e8
	x.Auth.LiveBonds[0].Strength = 1
	x.Auth.PenaltyComps = 2
	choice := func(symbol string) (*BondStatus, *BondChoice) {
		st := bondStatus(x, dex.Simnet, fundsOf)
		return st, st.Choice(symbol)
	}
	if _, c := choice("VAR"); c.Held != 10e8 || *bondCap(c, 1, 0) != 12e8 || *bondCap(c, 0, 0) != 12e8 || *bondCap(c, 1, 2) != 24e8 {
		t.Errorf("one old bond: held %d, caps %d, %d with renewal off, %d for 2 penalties",
			c.Held, *bondCap(c, 1, 0), *bondCap(c, 0, 0), *bondCap(c, 1, 2))
	}
	x.Auth.ExpiredBonds = []*db.Bond{
		{AssetID: mon.BipID, Amount: 10e8, Strength: 1},
		{AssetID: btc.BipID, Amount: 120_000}, // 4 bonds at BTC's amount
	}
	x.Auth.PendingStrength = 1
	if _, c := choice("VAR"); c.Bonded != 22e8 || c.Held != 22e8 { // 10 + 10, and 2 pending
		t.Errorf("VAR: counted %d, held %d, want 22e8", c.Bonded, c.Held)
	}
	if _, c := choice("BTC"); c.Bonded != 7*30_000 || c.Held != 5*30_000 { // 1 live, 1 pending, 1 + 4 expired; its own 1 + 4
		t.Errorf("BTC: counted %d, held %d, want 7 and 5 bonds", c.Bonded, c.Held)
	}
	st, c := choice("BTC")
	f, err := bondCoinForm(st, c)
	if err != nil || f.BondAssetID == nil || *f.BondAssetID != btc.BipID || f.TargetTier != nil || f.PenaltyComps != nil ||
		f.MaxBondedAmt == nil || *f.MaxBondedAmt != 4*3*30_000 {
		t.Errorf("renewal in BTC: form %+v, %v", f, err)
	}
	st, c = choice("VAR")
	if f, err := bondCoinForm(st, c); err != nil || *f.MaxBondedAmt != 22e8+3*2e8 {
		t.Errorf("renewal in VAR: form %+v, %v, want what is held and 3 bonds", f, err)
	}
	if f := extraBondForm(1, 1, c); *f.MaxBondedAmt != 22e8+2*2e8 {
		t.Errorf("an extra bond: cap %d, want what is held and 2 bonds", *f.MaxBondedAmt)
	}
	// A prepaid bond is the server's word, its strength too: core counts it,
	// the cap does not.
	x.Auth.LiveBonds = append(x.Auth.LiveBonds, &db.Bond{AssetID: account.PrepaidBondID, Strength: 1e9})
	x.Auth.LiveStrength += 1e9
	st, c = choice("VAR")
	if c.Bonded < 1e9*2e8 || c.Held != 22e8 {
		t.Errorf("a prepaid bond of strength 1e9: counted %d, held %d", c.Bonded, c.Held)
	}
	if f, err := bondCoinForm(st, c); err != nil || *f.MaxBondedAmt != 22e8+3*2e8 {
		t.Errorf("renewal in VAR with a prepaid bond: form %+v, %v, want the cap without it", f, err)
	}
	// A bond core found no key of may be anyone's that the server names: its
	// real amount does not lift the cap either.
	x.Auth.LiveBonds = append(x.Auth.LiveBonds, &db.Bond{AssetID: mon.BipID, Amount: 1e12, Strength: 1, KeyIndex: math.MaxUint32})
	x.Auth.ExpiredBonds = append(x.Auth.ExpiredBonds, &db.Bond{AssetID: mon.BipID, Amount: 1e12, Strength: 1, KeyIndex: math.MaxUint32})
	st, c = choice("VAR")
	if f, err := bondCoinForm(st, c); err != nil || c.Held != 22e8 || *f.MaxBondedAmt != 22e8+3*2e8 {
		t.Errorf("renewal in VAR with a bond of no key of ours: held %d, form %+v, %v, want the cap without it", c.Held, f, err)
	}
}

// TestLastPenalty reads the newest penalty out of core's notifications.
func TestLastPenalty(t *testing.T) {
	note := func(topic core.Topic, rule string, stamp uint64) *db.Notification {
		return &db.Notification{TopicID: topic, TimeStamp: stamp, DetailText: "Penalty from DEX at h\nlast broken rule: " + rule + "\ntime: x\ndetails:\n\"d\"\n"}
	}
	got := lastPenalty([]*db.Notification{note(core.TopicDEXConnected, "no", 9000), note(core.TopicPenalized, "FailureToAct", 8000), note(core.TopicPenalized, "PreimageReveal", 7000)})
	if want := (&Penalty{Rule: "FailureToAct", Time: time.UnixMilli(8000)}); !reflect.DeepEqual(got, want) {
		t.Errorf("last penalty %+v, want %+v", got, want)
	}
	if got := lastPenalty(nil); got != nil {
		t.Errorf("no penalty: %+v", got)
	}
}

// TestBondRefusal: core's refusals as the page names them, any other as is.
func TestBondRefusal(t *testing.T) {
	other := errors.New("failed to connected re-enabled account")
	for msg, want := range map[string]error{
		"login or register first":                   ErrTradingNotLoggedIn,
		"cannot disable account with active orders": ErrTradingActiveOrder,
		"insufficient funds. need 5, have 3":        ErrTradingInsufficientFunds,
		"insufficient available balance":            ErrTradingInsufficientFunds,
	} {
		if got := bondRefusal(errors.New(msg)); got != want {
			t.Errorf("%q: %v, want %v", msg, got, want)
		}
	}
	if got := bondRefusal(other); got != other {
		t.Errorf("another refusal: %v", got)
	}
	if bondRefusal(nil) != nil {
		t.Error("no refusal: an error")
	}
}

// TestRenewalCapped: a raise of the server's bond amount past core's limit on
// what it holds in bonds flags the renewal once a bond is due, and the limit
// SetBondCoin sends for the coin clears it; no limit, renewal off or a
// disabled account flag nothing.
func TestRenewalCapped(t *testing.T) {
	x := bondExchange()
	x.Auth.WeakStrength = 1 // the live bond due for renewal
	x.Auth.MaxBondedAmt = 4 * 10e8
	if c := bondStatus(x, dex.Simnet, fundsOf).RenewalCapped(); c != nil {
		t.Fatalf("4 bonds of room: capped in %s", c.Symbol)
	}
	x.BondAssets[dex.BipIDSymbol(mon.BipID)].Amt = 35e8
	st := bondStatus(x, dex.Simnet, fundsOf)
	c := st.RenewalCapped()
	if c == nil || c.Symbol != "VAR" || c.Amount != 35e8 {
		t.Fatalf("raised to 35 VAR under a limit of 40: %+v", c)
	}
	form, err := bondCoinForm(st, c)
	if err != nil {
		t.Fatal(err)
	}
	x.Auth.MaxBondedAmt = *form.MaxBondedAmt
	if c := bondStatus(x, dex.Simnet, fundsOf).RenewalCapped(); c != nil {
		t.Errorf("the limit sent again, %d: still capped", x.Auth.MaxBondedAmt)
	}
	x.Auth.MaxBondedAmt = 35e8 + 35e8 - 1
	if bondStatus(x, dex.Simnet, fundsOf).RenewalCapped() == nil {
		t.Error("room for less than one bond: not capped")
	}
	x.Auth.MaxBondedAmt = 35e8 + 35e8
	if c := bondStatus(x, dex.Simnet, fundsOf).RenewalCapped(); c != nil {
		t.Error("room for one bond: capped")
	}
	x.Auth.WeakStrength = 0
	if c := bondStatus(x, dex.Simnet, fundsOf); c.RenewalCapped() != nil {
		t.Error("no bond due: capped")
	}
	x.Auth.MaxBondedAmt = 35e8 + 35e8 - 1
	if c := bondStatus(x, dex.Simnet, fundsOf); c.RenewalCapped() != nil {
		t.Error("no room, but no bond due: capped")
	}
	x.Auth.MaxBondedAmt = 35e8 + 35e8
	x.Auth.WeakStrength = 1 // the live bond due for renewal, and a penalty covered: two due
	x.Auth.PenaltyComps, x.Auth.Rep.Penalties = 1, 1
	if st := bondStatus(x, dex.Simnet, fundsOf); st.Due != 2 || st.RenewalCapped() == nil {
		t.Errorf("room for one of %d bonds due: not capped", st.Due)
	}
	x.Auth.MaxBondedAmt = 35e8 // below what is bonded
	for name, off := range map[string]func(st *BondStatus){
		"no limit":    func(st *BondStatus) { st.MaxBonded = 0 },
		"renewal off": func(st *BondStatus) { st.TargetTier = 0 },
		"disabled":    func(st *BondStatus) { st.Disabled = true },
		"no account":  func(st *BondStatus) { st.Account = false },
	} {
		st := bondStatus(x, dex.Simnet, fundsOf)
		if st.RenewalCapped() == nil {
			t.Fatalf("%s: below the limit, not capped", name)
		}
		off(st)
		if c := st.RenewalCapped(); c != nil {
			t.Errorf("%s: capped", name)
		}
	}
}

// TestBondEdges: the bounds of the status's own checks: the states a penalty
// or an expired bond does not make, the clamps, the balance core does not
// report, and the cap at a tier above 1.
func TestBondEdges(t *testing.T) {
	if (&BondStatus{Pending: []PendingBond{{}}, Expired: []TradingBond{{}}}).AwaitsFirst() {
		t.Error("a bond waiting with an expired one: awaits the first")
	}
	for name, st := range map[string]*BondStatus{
		"no penalty": {Account: true, EffectiveTier: 0},
		"at tier 1":  {Account: true, Penalties: 1, EffectiveTier: 1},
	} {
		if st.Suspended() {
			t.Errorf("%s: suspended", name)
		}
	}
	if n := (&BondStatus{Penalties: 1, ExtraHeld: 2}).ExtraBonds(); n != 0 {
		t.Errorf("more extra bonds held than penalties: %d lacking, want 0", n)
	}
	choice := func(available, reserved uint64) *BondStatus {
		return &BondStatus{ServerKnown: true, Account: true, TargetTier: 1, Coin: "BTC", Due: 1,
			Choices: []BondChoice{{Symbol: "BTC", Amount: 1000, FeeBuffer: 10, Available: available, Reserved: reserved}}}
	}
	if st := choice(1000, 1010); st.Missing(st.Choice("BTC")) != 0 {
		t.Error("enough with the renewal's reserve: missing")
	}
	if st := choice(500, 500); st.Missing(st.Choice("BTC")) != 1010 {
		t.Errorf("1000 of 2010: %d missing, want 1010", st.Missing(st.Choice("BTC")))
	}
	unread := choice(0, 0)
	unread.Choices[0].Unread = true
	if c, _ := unread.RenewalShort(); c != nil {
		t.Error("balance unread: named short")
	}
	over := choice(0, 0)
	over.MaxBonded, over.Choices[0].Bonded = 1000, 2000
	if over.RenewalCapped() == nil {
		t.Error("more bonded than the limit: not capped")
	}

	x := bondExchange()
	x.Auth.TargetTier = 0
	if st := bondStatus(x, dex.Simnet, fundsOf); st.TargetTier != 0 {
		t.Errorf("renewal off: target tier %d, want 0", st.TargetTier)
	}
	for amt, kept := range map[uint64]bool{1e14: true, 1e14 + 1: false} { // a million coins
		x := bondExchange()
		x.BondAssets[dex.BipIDSymbol(ltc.BipID)].Amt = amt
		if got := bondStatus(x, dex.Simnet, fundsOf).Choice("LTC") != nil; got != kept {
			t.Errorf("an LTC bond of %d atoms: offered %v, want %v", amt, got, kept)
		}
	}
	for name, funds := range map[string]func(uint32) (*core.WalletBalance, uint64, error){
		"no balance": func(uint32) (*core.WalletBalance, uint64, error) { return &core.WalletBalance{}, 5, nil },
		"an error with a balance": func(uint32) (*core.WalletBalance, uint64, error) {
			return &core.WalletBalance{Balance: &db.Balance{}}, 5, errors.New("stale")
		},
	} {
		if c := bondStatus(bondExchange(), dex.Simnet, funds).Choice("BTC"); c == nil || !c.Unread {
			t.Errorf("%s: %+v, want BTC unread", name, c)
		}
	}
	st := &BondStatus{TargetTier: 2}
	form, err := bondCoinForm(st, &BondChoice{Symbol: "BTC", Amount: 1000})
	if err != nil || *form.MaxBondedAmt != 8000 {
		t.Errorf("tier 2: cap %v %v, want 4 bonds of 1000 for each tier, 8000", form, err)
	}
}

// TestFirstBondDuringTurnOn: a turn-on refuses a first bond at once; after it
// the post goes on, and does not keep the turn-on lock.
func TestFirstBondDuringTurnOn(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	mgr.dex.turnOn.Lock()
	err = mgr.PostFirstBond("VAR", 1, "")
	mgr.dex.turnOn.Unlock()
	if !errors.Is(err, ErrTradingTurningOn) {
		t.Errorf("a first bond during a turn-on: %v, want ErrTradingTurningOn", err)
	}
	if err := mgr.PostFirstBond("VAR", 1, ""); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("a first bond after the turn-on, trading not running: %v, want ErrTradingNotRunning", err)
	}
	if !mgr.dex.turnOn.TryLock() {
		t.Error("the first bond kept the turn-on lock")
	}
	mgr.dex.turnOn.Unlock() // also a kept one, which Shutdown would wait for
}
