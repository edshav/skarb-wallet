//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// penaltyCase is one Skarb at tier 1, suspended by one or two failed matches
// as maker.
type penaltyCase struct {
	name      string
	coin      uint32
	penalties uint16
	r         *swapRig
	first     TradingBond
}

// status is the case's bonds as the Bond page reads them.
func (c *penaltyCase) status(t *testing.T) *BondStatus {
	t.Helper()
	st, err := c.r.h.mgr.TradingBondStatus()
	if err != nil {
		t.Fatalf("%s: %v", c.name, err)
	}
	return st
}

// failAsMaker books a sale of Skarb's and has the counterparty take it while
// Skarb's wallet is off the network, so its swap never goes out and the
// server counts a failure to act as maker.
func (c *penaltyCase) failAsMaker(t *testing.T) {
	t.Helper()
	before := c.status(t).Score
	id := c.r.trade(true, c.r.h.w.CancelSync)
	waitFor(t, c.name+": the match", time.Minute, func() bool { return c.r.match(id) != nil })
	waitFor(t, c.name+": the server's penalty", 4*time.Minute, func() bool { return c.status(t).Score < before })
	if m := c.r.match(id); m.Swap != nil {
		t.Fatalf("%s: Skarb swapped, want no swap as maker: %+v", c.name, m)
	}
	if err := c.r.h.w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c.name+": Skarb's wallet synced again", 2*time.Minute, func() bool {
		st := c.r.h.core.WalletState(mon.BipID)
		return c.r.h.w.IsSynced() && st != nil && st.Synced && st.PeerCount > 0
	})
}

// trades places an order through core, waits for it on the book and cancels
// it.
func (c *penaltyCase) trades(t *testing.T, when string) {
	t.Helper()
	id := c.r.order(c.r.h.core, hStartup, true)
	waitFor(t, c.name+": the order booked "+when, time.Minute, func() bool {
		o, err := c.r.h.core.Order(id)
		return err == nil && o.Status == order.OrderStatusBooked
	})
	cancelBooked(t, c.r.h.core, id)
}

// TestExtraBondKeepsTrading: an account at tier 1, suspended by its
// penalties, has an order refused; after the extra-bond control its orders go
// through, and they still do once its first bond was renewed. With a VAR, a
// BTC and an LTC bond, and with a VAR bond and two penalties, side by side; the
// second penalty comes after the first is covered, and raises the cover.
//
// It needs the dcrdex harness's server started with --penaltythreshold=4, so
// that one failed match as maker is one penalty: set SKARB_PENALTY_SERVER=1
// on a claim of its own, and start the server plain again after it.
func TestExtraBondKeepsTrading(t *testing.T) {
	if os.Getenv("SKARB_PENALTY_SERVER") == "" {
		t.Skip("needs the dcrdex server started with --penaltythreshold=4, and SKARB_PENALTY_SERVER=1")
	}
	cases := []*penaltyCase{
		{name: "VAR", coin: mon.BipID, penalties: 1},
		{name: "BTC", coin: btc.BipID, penalties: 1},
		{name: "LTC", coin: ltc.BipID, penalties: 1},
		{name: "VAR, two penalties", coin: mon.BipID, penalties: 2},
	}
	for _, c := range cases {
		h := newTradingHarness(t)
		h.ltcSynced(t)
		c.r = &swapRig{t: t, h: h}
		// VAR for the orders, and for a VAR bond, its extra bonds and what
		// core holds back for each.
		h.fund(t, 3, 0)
		h.fund(t, 100, 0)
		if c.coin != mon.BipID {
			h.fundNative(t, c.coin, "0.2")
		}
		st := c.status(t)
		ch := st.Choice(coinSymbol(c.coin))
		if ch == nil {
			t.Fatalf("%s: no bond choice in %+v", c.name, st)
		}
		from := time.Now()
		if err := h.mgr.PostFirstBond(ch.Symbol, ch.Amount, hStartup); err != nil {
			t.Fatalf("%s: first bond: %v", c.name, err)
		}
		to := time.Now()
		waitFor(t, c.name+": the server to hold the bond", 3*time.Minute, func() bool {
			if len(c.status(t).Live) > 0 {
				return true
			}
			mineAll(t)
			time.Sleep(2 * time.Second)
			return false
		})
		got := c.status(t)
		c.first = got.Live[0]
		if got.TargetTier != 1 || got.Coin != ch.Symbol || c.first.Symbol != ch.Symbol || c.first.Atoms != ch.Amount {
			t.Errorf("%s: after the first bond: %+v, want renewal on with the bond", c.name, got)
		}
		// "Locked until about" before the post, against the bond's lock time.
		if lock := c.first.RefundAfter; lock.Before(from.Add(st.Lifetime-2*time.Second)) || lock.After(to.Add(st.Lifetime)) {
			t.Errorf("%s: refund after %v, shown %v after a post between %v and %v", c.name, lock, st.Lifetime, from, to)
		}
	}
	for _, c := range cases {
		// One penalty at a time: at tier 1 one suspends the account, which
		// then places no order to earn the next. Each penalty has a
		// counterparty of its own, as its bond, posted with no renewal,
		// expires on simnet within minutes.
		for n := uint16(1); n <= c.penalties; n++ {
			c.r.cp, c.r.stopCp = newCounterparty(t)
			c.failAsMaker(t)
			c.r.stopCp()
			st := c.status(t)
			if !st.Suspended() || st.Penalties != n || st.LastPenalty == nil || st.LastPenalty.Rule != "FailureToAct" {
				t.Fatalf("%s: %+v (last penalty %+v), want suspended with %d penalties", c.name, st, st.LastPenalty, n)
			}
			_, err := c.r.h.core.Trade([]byte(hStartup), &core.TradeForm{
				Host: vardexHosts[c.r.h.mgr.NetType()], IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
			})
			if !errors.Is(err, core.ErrAccountSuspended) {
				t.Fatalf("%s: an order while suspended with %d penalties: %v, want refused", c.name, n, err)
			}
			if ch, needs, ok := st.ExtraBond(); !ok || ch.Available < needs {
				t.Fatalf("%s: extra bond for %d penalties needs %d of %+v", c.name, n, needs, ch)
			}
			if err := c.r.h.mgr.CoverPenalties(st.Penalties, st.Coin, st.Choice(st.Coin).Amount); err != nil {
				t.Fatalf("%s: extra bond for %d penalties: %v", c.name, n, err)
			}
			waitFor(t, fmt.Sprintf("%s: the extra bonds for %d penalties held by the server", c.name, n), 4*time.Minute, func() bool {
				if c.status(t).EffectiveTier >= 1 {
					return true
				}
				mineAll(t)
				time.Sleep(2 * time.Second)
				return false
			})
		}
		c.trades(t, "after the extra bond")
	}
	for _, c := range cases {
		waitFor(t, c.name+": the first bond renewed", 15*time.Minute, func() bool {
			st := c.status(t)
			renewed := len(st.Live) > 0 && st.EffectiveTier >= 1
			for _, b := range st.Live {
				renewed = renewed && b.RefundAfter.After(c.first.RefundAfter)
			}
			if renewed {
				return true
			}
			mineAll(t)
			time.Sleep(5 * time.Second)
			return false
		})
		c.trades(t, "after the renewal")
	}
}

// TestFirstBondFindsAccount: two profiles on one seed, both turned on before
// the account has a bond, so each core holds the view-only record. The first
// posts the first bond; the second's first bond then posts none, as core's own
// lookup finds the account paid, and renewal goes on in the coin picked, with
// the cap, the found bond kept.
func TestFirstBondFindsAccount(t *testing.T) {
	firstBond := func(mgr *AssetsManager) *BondChoice {
		t.Helper()
		st, err := mgr.TradingBondStatus()
		if err != nil {
			t.Fatal(err)
		}
		if st.Account || !st.NoBond() {
			t.Fatalf("before the first bond: %+v, want no account", st)
		}
		ch := st.Choice("VAR")
		if ch == nil {
			t.Fatalf("no VAR bond choice in %+v", st)
		}
		if err := mgr.PostFirstBond(ch.Symbol, ch.Amount, hStartup); err != nil {
			t.Fatalf("first bond: %v", err)
		}
		return ch
	}
	h := newTradingHarness(t)
	seed, err := h.w.DecryptSeed(hSpend)
	if err != nil {
		t.Fatal(err)
	}
	mgr := newHarnessManager(t)
	a, err := mgr.RestoreDCRWallet("restored", seed, hSpend, sharedW.WordSeed33, sharedW.PassphraseTypePass)
	if err != nil {
		t.Fatal(err)
	}
	rw := a.(*dcr.Asset)
	rw.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := rw.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the restored wallet's sync", time.Minute, rw.IsSynced)
	if err := mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, nil); err != nil {
		t.Fatal(err)
	}
	r := &tradingHarness{mgr: mgr, w: rw, core: mgr.dex.core, acct: uint32(rw.ReadInt32ConfigValueForKey(tradingAccountKey, -1))}
	waitFor(t, "the restored DEX VAR wallet's sync", 2*time.Minute, func() bool {
		s := r.core.WalletState(mon.BipID)
		return s != nil && s.Synced
	})
	h.fund(t, 3, 0)
	firstBond(h.mgr)
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		if st, err := h.mgr.TradingBondStatus(); err == nil && len(st.Live) > 0 {
			return true
		}
		mineAll(t)
		time.Sleep(2 * time.Second)
		return false
	})
	r.fund(t, 3, 0)
	ch := firstBond(mgr)
	x, err := r.core.Exchange(vardexHosts[utils.Simulation])
	if err != nil {
		t.Fatal(err)
	}
	if au := x.Auth; x.ViewOnly || au.TargetTier != 1 || au.BondAssetID != mon.BipID || au.MaxBondedAmt != 4*ch.Amount ||
		len(au.PendingBonds) != 0 || len(au.LiveBonds) != 1 {
		t.Errorf("after a first bond that found the account: view-only %v, tier %d in %d, cap %d, %d pending, %d live; "+
			"want renewal on in VAR with a cap of 4 bonds, %d, and the found bond only",
			x.ViewOnly, au.TargetTier, au.BondAssetID, au.MaxBondedAmt, len(au.PendingBonds), len(au.LiveBonds), 4*ch.Amount)
	}
}

// TestRenewalOffLoginRefused: renewal turned off while the server refuses the
// login, as it does a new account's until its first bond confirms, is stored:
// it is still off after a restart. A BTC bond: the VAR harness mines by
// itself, which would confirm a VAR one.
func TestRenewalOffLoginRefused(t *testing.T) {
	h := newTradingHarness(t)
	h.fundNative(t, btc.BipID, "0.2")
	status := func(when string, tier uint64) {
		t.Helper()
		st, err := h.mgr.TradingBondStatus()
		if err != nil {
			t.Fatal(err)
		}
		if !st.Account || !st.AwaitsFirst() || st.TargetTier != tier {
			t.Fatalf("%s: %+v, want the first bond pending and target tier %d", when, st, tier)
		}
	}
	st, err := h.mgr.TradingBondStatus()
	if err != nil {
		t.Fatal(err)
	}
	ch := st.Choice("BTC")
	if ch == nil {
		t.Fatalf("no BTC bond choice in %+v", st)
	}
	if err := h.mgr.PostFirstBond(ch.Symbol, ch.Amount, hStartup); err != nil {
		t.Fatalf("first bond: %v", err)
	}
	h = h.restart(t) // its login is refused: no block has confirmed the bond
	status("after the first bond and a restart", 1)
	if err := h.mgr.SetBondRenewal(true, ch.Symbol, ch.Amount); !errors.Is(err, ErrTradingNotLoggedIn) {
		t.Fatalf("renewal on: %v, want ErrTradingNotLoggedIn", err)
	}
	if err := h.mgr.SetBondRenewal(false, "", 0); err != nil {
		t.Fatalf("renewal off: %v", err)
	}
	h = h.restart(t)
	status("renewal off, after a restart", 0)
}
