//go:build harness && !android && !ios

package libwallet

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// fundNative sends amt of a BTC or LTC harness's coin from its alpha wallet
// to core's wallet of that coin, mined, and waits for core to see it. A fresh
// SPV wallet syncs first: the regtest chains grow with every run.
func (h *tradingHarness) fundNative(t *testing.T, assetID uint32, amt string) {
	t.Helper()
	chain := dex.BipIDSymbol(assetID)
	waitFor(t, "core's "+chain+" wallet synced", 5*time.Minute, func() bool {
		st := h.core.WalletState(assetID)
		return st != nil && st.Synced
	})
	addr, err := h.core.NewDepositAddress(assetID)
	if err != nil {
		t.Fatal(err)
	}
	nativeCtl(t, chain, "alpha", "sendtoaddress", addr, amt)
	nativeCtl(t, chain, "mine-alpha", "1")
	waitFor(t, "core's "+chain+" funds", time.Minute, func() bool {
		bal, err := h.core.AssetBalance(assetID)
		return err == nil && bal.Available > 0
	})
}

// mineAll mines a block on the VAR, BTC and LTC chains. Core refunds a BTC
// or LTC bond once its chain's median time passes the lock time.
func mineAll(t *testing.T) {
	t.Helper()
	mineVAR(t, 1)
	nativeCtl(t, "btc", "mine-alpha", "1")
	nativeCtl(t, "ltc", "mine-alpha", "1")
}

// bonds returns every bond core holds for the simnet server, refunded or not.
func (h *tradingHarness) bonds(t *testing.T) []*db.Bond {
	t.Helper()
	_, bonds, err := h.core.AccountExport([]byte(hStartup), vardexHosts[utils.Simulation])
	if err != nil {
		t.Fatal(err)
	}
	return bonds
}

// bondCase is one Skarb whose VARDEX account registered with a bond of one
// coin, renewal on with that coin (target tier 1): the bond cases run with
// a VAR, a BTC and an LTC bond, side by side.
type bondCase struct {
	h        *tradingHarness
	sym      string // as the refusal names it
	amt      uint64
	posted   []string  // the bonds core held once the server held this one
	postedAt time.Time // when the bond was posted
}

// postBondCases starts a Skarb for each of VAR, BTC and LTC, posts each one's
// bond and waits for the server to hold all three.
func postBondCases(t *testing.T) []*bondCase {
	t.Helper()
	host := vardexHosts[utils.Simulation]
	var cases []*bondCase
	for _, id := range []uint32{mon.BipID, btc.BipID, ltc.BipID} {
		h := newTradingHarness(t)
		h.ltcSynced(t)
		xc, err := h.core.GetDEXConfig(host, nil)
		if err != nil {
			t.Fatal(err)
		}
		amt := xc.BondAssets[dex.BipIDSymbol(id)].Amt
		// The bond and renewal's reserve.
		if id == mon.BipID {
			h.fund(t, float64(amt)/1e8+2, 0)
		} else {
			h.fundNative(t, id, "0.1")
		}
		cases = append(cases, &bondCase{h: h, sym: coinSymbol(id), amt: amt})
	}
	for i, id := range []uint32{mon.BipID, btc.BipID, ltc.BipID} {
		c, maintain := cases[i], true
		c.postedAt = time.Now()
		if _, err := c.h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: []byte(hStartup), Asset: &id, Bond: c.amt, MaintainTier: &maintain}); err != nil {
			t.Fatalf("%s bond: %v", c.sym, err)
		}
		c.named(t, "bond broadcast", c.h.blocked(t, c.sym+" bond broadcast"))
	}
	waitFor(t, "the server to hold the three bonds", 5*time.Minute, func() bool {
		held := 0
		for _, c := range cases {
			if x, err := c.h.core.Exchange(host); err == nil && x.Auth.LiveStrength >= 1 {
				held++
			}
		}
		if held == len(cases) {
			return true
		}
		mineAll(t)
		time.Sleep(2 * time.Second)
		return false
	})
	for _, c := range cases {
		c.posted = c.h.bondIDs(t)
	}
	return cases
}

// named fails unless the refusal names this case's bond alone, with a
// refund date ahead.
func (c *bondCase) named(t *testing.T, what string, b *TradingResetBlockedError) {
	t.Helper()
	if len(b.Bonds) != 1 || b.Bonds[0].Symbol != c.sym || b.Bonds[0].Atoms != c.amt || !b.Bonds[0].RefundAfter.After(time.Now()) {
		t.Errorf("%s %s: bonds %+v, want the %s bond of %d with a refund date ahead", c.sym, what, b.Bonds, c.sym, c.amt)
	}
}

// waitRefunds mines a block on each chain every 15 s until each case's core
// has refunded every bond, and fails if a bond posted after the case's own
// appears.
func waitRefunds(t *testing.T, cases []*bondCase, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		held := 0
		for _, c := range cases {
			for _, b := range c.h.bonds(t) {
				if id := bondID(b); !slices.Contains(c.posted, id) {
					t.Fatalf("%s: a new %s bond %s while waiting for the refunds", c.sym, coinSymbol(b.AssetID), id)
				}
				if !b.Refunded {
					held++
				}
			}
		}
		if held == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d bonds not refunded within %v", held, timeout)
		}
		mineAll(t)
		time.Sleep(15 * time.Second)
	}
}

func bondID(b *db.Bond) string { return fmt.Sprintf("%d:%x", b.AssetID, b.CoinID) }

// bondIDs lists the bonds core holds, refunded or not.
func (h *tradingHarness) bondIDs(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, b := range h.bonds(t) {
		ids = append(ids, bondID(b))
	}
	return ids
}

// nativeHeld fails unless renewal's reserve is held, and the refusal names
// core's balance of assetID without it, alone.
func (h *tradingHarness) nativeHeld(t *testing.T, what string, assetID uint32, b *TradingResetBlockedError) {
	t.Helper()
	bal, err := h.core.AssetBalance(assetID)
	if err != nil {
		t.Fatal(err)
	}
	want := bal.Available + bal.Immature + bal.Locked - bal.BondReserves
	if bal.BondReserves == 0 || len(b.Balances) != 1 || b.Balances[0].Symbol != coinSymbol(assetID) || b.Balances[0].Atoms != want {
		t.Errorf("%s: reserve %d, balances %+v; want a reserve and the %s balance of %d without it", what, bal.BondReserves, b.Balances, coinSymbol(assetID), want)
	}
}

// sendNativeOut sends core's whole BTC and LTC balances back to the harness,
// so the reset's refusal for them lifts.
func (h *tradingHarness) sendNativeOut(t *testing.T) {
	t.Helper()
	for _, id := range []uint32{btc.BipID, ltc.BipID} {
		chain := dex.BipIDSymbol(id)
		var bal *core.WalletBalance
		waitFor(t, "core's "+chain+" balance spendable", 2*time.Minute, func() bool {
			var err error
			bal, err = h.core.AssetBalance(id)
			if err == nil && bal.Immature+bal.Locked == 0 {
				return true
			}
			nativeCtl(t, chain, "mine-alpha", "1")
			time.Sleep(2 * time.Second)
			return false
		})
		if bal.Available == 0 {
			continue
		}
		if _, err := h.core.Send([]byte(hStartup), id, bal.Available, nativeCtl(t, chain, "alpha", "getnewaddress"), true); err != nil {
			t.Fatalf("sending core's %s out: %v", chain, err)
		}
		nativeCtl(t, chain, "mine-alpha", "1")
		waitFor(t, "core's "+chain+" wallet empty", time.Minute, func() bool {
			bal, err := h.core.AssetBalance(id)
			return err == nil && bal.Available+bal.Immature+bal.Locked == 0
		})
	}
}

// TestBondsRenewalOff, for a VAR, a BTC and an LTC bond, each its
// account's renewal coin: with the bond held and renewal on, the reset is
// refused naming the bond and renewal, and for BTC and LTC a balance without
// renewal's reserve. With renewal turned off, the reserve is released and
// core posts no new bond; Skarb is restarted before the lock time, the bond
// refunds with the target tier at 0, and the refusal for it lifts. Then, with
// the server stopped after core read its config, renewal turned on with no
// bond held is refused: with VAR until the account is disabled; with BTC, whose
// reserve core keeps for a disabled account, until renewal is turned off.
func TestBondsRenewalOff(t *testing.T) {
	host := vardexHosts[utils.Simulation]
	cases := postBondCases(t)
	off := uint64(0)
	for _, c := range cases {
		b := c.h.blocked(t, c.sym+" bond held, renewal on")
		c.named(t, "bond held, renewal on", b)
		if !b.Renewal || b.Disabled || b.ServerUnreached {
			t.Errorf("%s bond held, renewal on: %+v, want renewal named", c.sym, b)
		}
		// BTC and LTC: the change of the bond's funding, without renewal's
		// reserve, which core counts as locked and does not send.
		id, _ := dex.BipSymbolID(strings.ToLower(c.sym))
		if c.sym != "VAR" {
			c.h.nativeHeld(t, c.sym+" bond held", id, b)
		}
		if err := c.h.core.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &off}); err != nil {
			t.Fatal(err)
		}
		b = c.h.blocked(t, c.sym+" renewal off")
		c.named(t, "renewal off", b)
		if b.Renewal || b.Disabled || b.ServerUnreached {
			t.Errorf("%s renewal off: %+v, want the bond alone", c.sym, b)
		}
		if bal, err := c.h.core.AssetBalance(id); err != nil || bal.BondReserves != 0 {
			t.Errorf("%s reserve after renewal off: %+v, %v", c.sym, bal, err)
		}
	}

	// Each past the time renewal would replace its bond, the lock time less
	// the server's bond expiry and core's 35 s buffer on simnet (core checks
	// every 20 s), then restarted before the lock time.
	for i, c := range cases {
		b := c.h.blocked(t, c.sym+" before the restart")
		lock := b.Bonds[0].RefundAfter
		x, err := c.h.core.Exchange(host)
		if err != nil {
			t.Fatal(err)
		}
		renewAt := lock.Add(-time.Duration(x.BondExpiry)*time.Second - 35*time.Second + 45*time.Second)
		for time.Now().Before(renewAt) {
			mineAll(t)
			time.Sleep(15 * time.Second)
		}
		if ids := c.h.bondIDs(t); !slices.Equal(ids, c.posted) {
			t.Fatalf("%s bonds after renewal's time %v, want %v: renewal off posted one", c.sym, ids, c.posted)
		}
		c.h = c.h.restart(t)
		if !time.Now().Before(lock) {
			t.Fatalf("%s restarted at %v, not before the lock time %v", c.sym, time.Now(), lock)
		}
		// Without the server's config Auth is empty: read it once core has it.
		waitFor(t, c.sym+" core's server config after the restart", time.Minute, func() bool {
			x, err = c.h.core.Exchange(host)
			return err == nil && len(x.BondAssets) > 0
		})
		if x.Auth.TargetTier != 0 {
			t.Fatalf("%s after the restart: target tier %d, want 0", c.sym, x.Auth.TargetTier)
		}
		cases[i] = c
	}
	for _, c := range cases {
		c.h.ltcSynced(t)
	}
	waitRefunds(t, cases, 15*time.Minute)
	for _, c := range cases {
		// VAR's case then has nothing left; BTC and LTC have the refund.
		var b *TradingResetBlockedError
		if _, err := c.h.mgr.CheckTradingReset(hStartup); err != nil && (!errors.As(err, &b) || len(b.Bonds) > 0 || b.Renewal) {
			t.Errorf("%s bond refunded: %v, want no bond or renewal named", c.sym, err)
		}
		c.h.sendNativeOut(t)
		if dust, err := c.h.mgr.CheckTradingReset(hStartup); err != nil || dust != nil {
			t.Fatalf("%s check after the refund, BTC and LTC sent out: %v, %v", c.sym, dust, err)
		}
	}

	// The server stopped: core keeps its config, so renewal can be turned on,
	// and posts nothing while disconnected. VAR's account: refused for
	// renewal alone, until the account is disabled, which renews nothing.
	serverUp := true
	t.Cleanup(func() {
		if !serverUp {
			dexServer(t, true)
		}
	})
	dexServer(t, false)
	serverUp = false
	for _, c := range cases[:2] {
		waitFor(t, c.sym+" core to lose the server", time.Minute, func() bool {
			x, err := c.h.core.Exchange(host)
			return err == nil && x.ConnectionStatus != comms.Connected
		})
	}
	h := cases[0].h
	one, varID := uint64(1), uint32(mon.BipID)
	if err := h.core.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &one, BondAssetID: &varID}); err != nil {
		t.Fatal(err)
	}
	b := h.blocked(t, "renewal on, no bond")
	if !b.Renewal || len(b.Bonds) > 0 || len(b.Balances) > 0 {
		t.Errorf("renewal on, no bond: %+v, want renewal alone", b)
	}
	var blocked *TradingResetBlockedError
	if err := h.mgr.ResetTrading(hStartup); !errors.As(err, &blocked) || !blocked.Renewal {
		t.Errorf("reset with renewal on: %v, want refused for renewal", err)
	}
	if err := h.mgr.DeleteWallet(h.w.GetWalletID(), hSpend, hStartup); !errors.As(err, &blocked) || !blocked.Renewal || h.mgr.WalletWithID(h.w.GetWalletID()) == nil {
		t.Errorf("delete of the trading wallet with renewal on: %v, want refused for renewal and the wallet kept", err)
	}
	if _, err := os.Stat(h.mgr.dexDir()); err != nil {
		t.Errorf("DEX data after the renewal refusals: %v", err)
	}
	if err := h.core.ToggleAccountStatus([]byte(hStartup), host, true); err != nil {
		t.Fatal(err)
	}
	if dust, err := h.mgr.CheckTradingReset(hStartup); err != nil || dust != nil {
		t.Fatalf("check with renewal on and the account disabled: %v, %v", dust, err)
	}

	// BTC's account: core keeps renewal's BTC reserve after the account is
	// disabled, so renewal is named until it is turned off.
	h = cases[1].h
	h.fundNative(t, btc.BipID, "0.1")
	btcID := uint32(btc.BipID)
	if err := h.core.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &one, BondAssetID: &btcID}); err != nil {
		t.Fatal(err)
	}
	if err := h.core.ToggleAccountStatus([]byte(hStartup), host, true); err != nil {
		t.Fatal(err)
	}
	b = h.blocked(t, "BTC reserve, account disabled")
	if !b.Renewal || len(b.Bonds) > 0 {
		t.Errorf("BTC reserve, account disabled: %+v, want renewal named", b)
	}
	h.nativeHeld(t, "BTC reserve, account disabled", btc.BipID, b)
	if err := h.core.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &off}); err != nil {
		t.Fatalf("renewal off on the disabled account: %v", err)
	}
	if bal, err := h.core.AssetBalance(btc.BipID); err != nil || bal.BondReserves != 0 {
		t.Errorf("BTC reserve after renewal off on the disabled account: %+v, %v", bal, err)
	}
	b = h.blocked(t, "BTC, renewal off")
	if b.Renewal || len(b.Balances) != 1 {
		t.Errorf("BTC, renewal off: %+v, want the BTC balance alone", b)
	}
	h.sendNativeOut(t)
	if dust, err := h.mgr.CheckTradingReset(hStartup); err != nil || dust != nil {
		t.Fatalf("check with BTC renewal off and sent out: %v, %v", dust, err)
	}
	dexServer(t, true)
	serverUp = true
}

// TestBondsServerGone, for a VAR, a BTC and an LTC bond: with the bond held
// and Skarb started while the server is stopped, the reset's refusal names
// the bond and disabling the account; once it is disabled, it names the bond
// as a disabled account's, and the bond refunds after its lock time passes on
// its chain, the server still stopped, and the refusal for it lifts.
func TestBondsServerGone(t *testing.T) {
	host := vardexHosts[utils.Simulation]
	cases := postBondCases(t)
	serverUp := true
	t.Cleanup(func() {
		if !serverUp {
			dexServer(t, true)
		}
	})
	dexServer(t, false)
	serverUp = false
	for _, c := range cases {
		c.h = c.h.restart(t)
		b := c.h.blocked(t, c.sym+" server out of reach since the start")
		c.named(t, "server out of reach since the start", b)
		if !b.ServerUnreached || b.Disabled || b.Renewal {
			t.Errorf("%s server out of reach since the start: %+v, want the server named", c.sym, b)
		}
		if err := c.h.core.ToggleAccountStatus([]byte(hStartup), host, true); err != nil {
			t.Fatal(err)
		}
		b = c.h.blocked(t, c.sym+" account disabled")
		c.named(t, "account disabled", b)
		if b.ServerUnreached || !b.Disabled || b.Renewal {
			t.Errorf("%s account disabled: %+v, want the bond as a disabled account's", c.sym, b)
		}
		c.h.ltcSynced(t)
	}
	waitRefunds(t, cases, 20*time.Minute)
	for _, c := range cases {
		c.h.sendNativeOut(t)
		if dust, err := c.h.mgr.CheckTradingReset(hStartup); err != nil || dust != nil {
			t.Fatalf("%s check after the refund, BTC and LTC sent out: %v, %v", c.sym, dust, err)
		}
	}
	dexServer(t, true)
	serverUp = true
}
