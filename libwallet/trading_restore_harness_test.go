//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses, and the
// dcrdex harness's lock times (harness-test.sh passes them).

package libwallet

import (
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// restoreSynced restores a wallet from seed into mgr and syncs it as the
// wallet pages do for a locked wallet with no accounts discovered: unlocked
// first, so the sync discovers the seed's accounts (home_page.go's
// promptUnlockAndSync).
func restoreSynced(t *testing.T, mgr *AssetsManager, name, seed string) *dcr.Asset {
	t.Helper()
	r, err := mgr.RestoreDCRWallet(name, seed, hSpend, sharedW.WordSeed33, sharedW.PassphraseTypePass)
	if err != nil {
		t.Fatal(err)
	}
	rw := r.(*dcr.Asset)
	rw.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := rw.UnlockWallet(hSpend); err != nil {
		t.Fatal(err)
	}
	if err := rw.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, name+" sync", 2*time.Minute, rw.IsSynced)
	return rw
}

// testRestoreAfterBadWallet: with a VAR swap waiting for its refund, a bond
// with renewal turned off and a booked VAR sell, the trading wallet fails to
// load and is deleted, which keeps core's data. After a restart, the wallet
// restored from its seed turns trading on again with its old trading account,
// which its sync discovered: core keeps its account with renewal off, the
// order stays booked, and the swap and the bond refund. extraFirst makes an
// account before the turn-on, so the trading account is 2, not 1.
func testRestoreAfterBadWallet(t *testing.T, extraFirst bool) {
	mgr := newHarnessManager(t)
	w := newSyncedWallet(t, mgr, "w")
	if extraFirst {
		if _, err := w.CreateNewAccount("Savings", hSpend); err != nil {
			t.Fatal(err)
		}
	}
	r := swapRigOn(t, turnOnHarness(t, mgr, w))
	h := r.h
	t.Logf("trading account before the delete: %d", h.acct)
	host := vardexHosts[utils.Simulation]
	x, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	acctID := x.AcctID
	bonds := h.bondIDs(t)
	off := uint64(0)
	if err := h.core.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &off}); err != nil {
		t.Fatal(err)
	}
	oldAcct := h.acct

	// A sell above the swap's rate stays booked: the counterparty's buy
	// matches the cheaper one.
	booked, err := h.core.Trade([]byte(hStartup), &core.TradeForm{
		Host: host, IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 2_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sell booked", time.Minute, func() bool {
		o, err := h.core.Order(booked.ID)
		return err == nil && o.Status == order.OrderStatusBooked
	})
	swap := r.trade(true, nil)
	waitFor(t, "the match", time.Minute, func() bool { return r.match(swap) != nil })
	r.stopCp()
	r.maker("refund", swap)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(swap).Swap != nil })

	id := h.w.GetWalletID()
	seed, err := h.w.DecryptSeed(hSpend)
	if err != nil {
		t.Fatal(err)
	}
	h.mgr.markWalletBad(h.w)
	if err := h.mgr.DeleteBadWallet(id); err != nil {
		t.Fatal(err)
	}
	shutdown(h.mgr)
	dir := filepath.Dir(h.mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err = NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}
	rw := restoreSynced(t, mgr, "restored", seed)
	accts, err := rw.GetAccountsRaw()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accts.Accounts {
		t.Logf("restored wallet's account %d %q", a.Number, a.Name)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("turn-on with the restored wallet: %v", err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("turn-on with the restored wallet still running after 3 minutes")
	}
	h = &tradingHarness{mgr: mgr, w: rw, acct: uint32(rw.ReadInt32ConfigValueForKey(tradingAccountKey, -1)), core: mgr.dex.core}
	r.h = h
	if h.acct != oldAcct {
		t.Errorf("trading account after the restore %d, want the old one, %d", h.acct, oldAcct)
	}
	if x, err := h.core.Exchange(host); err != nil || x.AcctID != acctID || x.Auth.TargetTier != 0 {
		t.Errorf("after the restore: account %v (%v), want %s with renewal off", x, err, acctID)
	}
	if o, err := h.core.Order(booked.ID); err != nil || o.Status != order.OrderStatusBooked {
		t.Errorf("the sell booked before the delete, after the restore: %v (%v), want booked", o, err)
	}
	cancelBooked(t, h.core, booked.ID)
	r.mined("the swap's refund after the restore", 6*time.Minute, func() bool {
		m := r.match(swap)
		return m != nil && m.Refund != nil
	})
	deadline := time.Now().Add(20 * time.Minute)
	for {
		held := 0
		for _, b := range h.bonds(t) {
			for _, before := range bonds {
				if bondID(b) == before && !b.Refunded {
					held++
				}
			}
		}
		if held == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d bonds from before the delete not refunded within 20 minutes", held)
		}
		mineVAR(t, 1)
		time.Sleep(15 * time.Second)
	}
}

func TestRestoreAfterBadWallet(t *testing.T) { testRestoreAfterBadWallet(t, false) }

func TestRestoreAfterBadWalletSecondAccount(t *testing.T) { testRestoreAfterBadWallet(t, true) }

// restoreFresh closes old's Skarb, restores its trading wallet from its seed
// into a fresh profile and turns trading on there. It returns the restored
// Skarb and when discovery started.
func restoreFresh(t *testing.T, old *tradingHarness) (*tradingHarness, time.Time) {
	t.Helper()
	seed, err := old.w.DecryptSeed(hSpend)
	if err != nil {
		t.Fatal(err)
	}
	shutdown(old.mgr)
	mgr := newHarnessManager(t)
	rw := restoreSynced(t, mgr, "restored", seed)
	var restoring time.Time
	err = mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, func(p TradingProgress) {
		if p.Stage == TradingStageRestoring {
			restoring = time.Now()
		}
	})
	if err != nil {
		t.Fatalf("turn-on with the restored wallet: %v", err)
	}
	if restoring.IsZero() {
		t.Fatal("the turn-on reported no restoring stage")
	}
	return &tradingHarness{mgr: mgr, w: rw, acct: uint32(rw.ReadInt32ConfigValueForKey(tradingAccountKey, -1)), core: mgr.dex.core}, restoring
}

// holdsAccount fails the test unless core holds a registered VARDEX account.
func (h *tradingHarness) holdsAccount(t *testing.T, what string) {
	t.Helper()
	if x, err := h.core.Exchange(vardexHosts[utils.Simulation]); err != nil || x.ViewOnly {
		t.Fatalf("%s: core holds no VARDEX account (%v)", what, err)
	}
}

// renewing fails unless h's account renews in assetID: target tier 1.
func (h *tradingHarness) renewing(t *testing.T, what string, assetID uint32) {
	t.Helper()
	x, err := h.core.Exchange(vardexHosts[utils.Simulation])
	if err != nil {
		t.Fatal(err)
	}
	if x.Auth.TargetTier != 1 || x.Auth.BondAssetID != assetID {
		t.Errorf("%s: target tier %d in %d, want 1 in %d", what, x.Auth.TargetTier, x.Auth.BondAssetID, assetID)
	}
}

// waitBondsRefunded mines a block on each chain every 15 s until h's core has
// refunded each of the bonds named.
func (h *tradingHarness) waitBondsRefunded(t *testing.T, what string, ids []string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		held := 0
		for _, b := range h.bonds(t) {
			if slices.Contains(ids, bondID(b)) && !b.Refunded {
				held++
			}
		}
		if held == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d bonds not refunded within %v", what, held, timeout)
		}
		mineAll(t)
		time.Sleep(15 * time.Second)
	}
}

// testRestoreBonds: a Skarb with a VAR, a BTC and an LTC bond the server
// holds, each closed and restored from its trading wallet's seed into a fresh
// profile, with discovery starting in the first quarter of the bond's life on
// the server, or with late in its last quarter. Right after the turn-on, core
// holds the bond, with renewal in its asset or off; after a restart before
// its lock time the bond refunds, and the BTC and LTC balances show.
func testRestoreBonds(t *testing.T, late bool) {
	host := vardexHosts[utils.Simulation]
	cases := postBondCases(t)
	x, err := cases[0].h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	if late {
		// The restores run one after another: an old Skarb left renewing
		// would post its next bond before its turn.
		off := uint64(0)
		for _, c := range cases {
			if err := c.h.core.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &off}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, c := range cases {
		assetID := []uint32{mon.BipID, btc.BipID, ltc.BipID}[i]
		bonds := c.h.bonds(t)
		if len(bonds) != 1 {
			t.Fatalf("%s: %d bonds before the restore, want 1", c.sym, len(bonds))
		}
		expiry := time.Unix(int64(bonds[0].LockTime-x.BondExpiry), 0)
		quarter := expiry.Sub(c.postedAt) / 4
		if late {
			// Start as the last quarter opens: the restores run one after
			// another, the third discovery about 66 s after the wait, and
			// the bonds expire within seconds of each other.
			start := expiry.Add(-quarter)
			for time.Now().Before(start) {
				mineAll(t)
				time.Sleep(min(time.Until(start), 15*time.Second))
			}
		}
		h, restoring := restoreFresh(t, c.h)
		if late && (restoring.After(expiry) || expiry.Sub(restoring) > quarter) {
			t.Fatalf("%s: discovery started %v before the expiry, want in the last quarter (%v)", c.sym, expiry.Sub(restoring), quarter)
		}
		if !late && restoring.Sub(c.postedAt) > quarter {
			t.Fatalf("%s: discovery started %v after the post, want in the first quarter (%v)", c.sym, restoring.Sub(c.postedAt), quarter)
		}
		h.holdsAccount(t, c.sym+" after the restore")
		if ids := h.bondIDs(t); !slices.Contains(ids, c.posted[0]) {
			t.Fatalf("%s: core's bonds after the restore %v, want %s", c.sym, ids, c.posted[0])
		}
		// Renewal turns on only if the bond's coin holds its reserve by
		// then: never for VAR (a fresh profile's trading account is new and
		// empty), and for BTC or LTC only once the restored wallet's rescan
		// has found its coins. Otherwise it stays off; never in another coin.
		x, err := h.core.Exchange(vardexHosts[utils.Simulation])
		if err != nil {
			t.Fatal(err)
		}
		on := x.Auth.TargetTier > 0
		if on && (assetID == mon.BipID || x.Auth.BondAssetID != assetID) {
			t.Errorf("%s after the restore: target tier %d in %d", c.sym, x.Auth.TargetTier, x.Auth.BondAssetID)
		}
		t.Logf("%s after the restore: renewal on %v", c.sym, on)
		c.h = h.restart(t)
	}
	for _, c := range cases {
		c.h.waitBondsRefunded(t, c.sym, c.posted, 20*time.Minute)
		if c.sym == "VAR" {
			continue
		}
		bal, err := c.h.core.AssetBalance([]uint32{btc.BipID, ltc.BipID}[slices.Index([]string{"BTC", "LTC"}, c.sym)])
		if err != nil || bal.Available+bal.Locked == 0 {
			t.Errorf("%s balance after the refund: %+v (%v), want some", c.sym, bal, err)
		}
	}
}

func TestRestoreBondEarly(t *testing.T) { testRestoreBonds(t, false) }

func TestRestoreBondLate(t *testing.T) { testRestoreBonds(t, true) }

// TestRestoreBondNotStored: a first bond broadcast, its Skarb closed before
// the bond's first confirmation; once the bond has the server's
// confirmations, a restore from the trading wallet's seed finds no account,
// as the server holds no such bond: item 14's accepted risk, on record.
func TestRestoreBondNotStored(t *testing.T) {
	host := vardexHosts[utils.Simulation]
	for _, assetID := range []uint32{mon.BipID, btc.BipID, ltc.BipID} {
		sym := coinSymbol(assetID)
		h := newTradingHarness(t)
		h.ltcSynced(t)
		// Core's own record: GetDEXConfig refuses a host core holds.
		xc, err := h.core.Exchange(host)
		if err != nil {
			t.Fatal(err)
		}
		ba := xc.BondAssets[dex.BipIDSymbol(assetID)]
		if assetID == mon.BipID {
			h.fund(t, float64(ba.Amt)/1e8+0.01, 0)
		} else {
			h.fundNative(t, assetID, "0.1")
		}
		if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: []byte(hStartup), Asset: &assetID, Bond: ba.Amt}); err != nil {
			t.Fatalf("%s bond: %v", sym, err)
		}
		seed, err := h.w.DecryptSeed(hSpend)
		if err != nil {
			t.Fatal(err)
		}
		shutdown(h.mgr)
		for i := uint32(0); i <= ba.Confs; i++ {
			mineAll(t)
		}
		mgr := newHarnessManager(t)
		rw := restoreSynced(t, mgr, "restored", seed)
		if err := mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, nil); err != nil {
			t.Fatalf("%s: turn-on with the restored wallet: %v", sym, err)
		}
		if x, err := mgr.dex.core.Exchange(host); err == nil && !x.ViewOnly {
			t.Errorf("%s: the restore found account %s, want none", sym, x.AcctID)
		}
		shutdown(mgr)
	}
}

// TestRestoreResumes: a restore's turn-on whose discovery finds the server
// out of reach waits for it and finishes once it is back; one cut short
// during discovery (Skarb shut down while it waits for the server), and one
// cut before it (shut down at the sync stage), each finish at the next
// start. Core then holds the bond, with renewal on once the new trading
// account holds its reserve.
func TestRestoreResumes(t *testing.T) {
	old := newTradingHarness(t)
	old.postBond(t)
	bond := old.bondIDs(t)
	seed, err := old.w.DecryptSeed(hSpend)
	if err != nil {
		t.Fatal(err)
	}
	shutdown(old.mgr)

	serverUp := true
	t.Cleanup(func() {
		if !serverUp {
			dexServer(t, true)
		}
	})
	for _, cut := range []string{"none", "during", "before"} {
		mgr := newHarnessManager(t)
		rw := restoreSynced(t, mgr, "restored", seed)
		var synced, restoring sync.Once
		onProgress := func(p TradingProgress) {
			switch {
			case p.Stage == TradingStageSync && cut == "before":
				// Held until core stops: discovery then runs on a stopped
				// core, as when Skarb stops between the wait and discovery.
				synced.Do(func() {
					done := mgr.coreDone()
					go shutdown(mgr)
					<-done
				})
			case p.Stage == TradingStageSync:
				synced.Do(func() {
					dexServer(t, false)
					serverUp = false
				})
			case p.Stage == TradingStageRestoring && cut == "during":
				restoring.Do(func() { go shutdown(mgr) })
			case p.Stage == TradingStageRestoring && cut == "none":
				// Discovery's first try has failed by the time the server is up.
				restoring.Do(func() {
					go func() {
						time.Sleep(5 * time.Second)
						dexServer(t, true)
						serverUp = true
					}()
				})
			}
		}
		// A turn-on ends once core stops, or once discovery finds the
		// server back: its retry waits 30 s.
		turnOn := make(chan error, 1)
		go func() { turnOn <- mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, onProgress) }()
		var err error
		select {
		case err = <-turnOn:
		case <-time.After(5 * time.Minute):
			t.Fatalf("cut %s discovery: the turn-on did not return", cut)
		}
		if cut == "none" {
			if err != nil {
				t.Fatalf("turn-on waiting for the server: %v", err)
			}
			h := &tradingHarness{mgr: mgr, w: rw, core: mgr.dex.core}
			h.holdsAccount(t, "turn-on waiting for the server")
			if ids := h.bondIDs(t); !slices.Contains(ids, bond[0]) {
				t.Errorf("turn-on waiting for the server: core's bonds %v, want %s", ids, bond[0])
			}
			shutdown(mgr)
			continue
		}
		if err == nil {
			t.Fatalf("cut %s discovery: the turn-on finished", cut)
		}
		if mgr.TradingWalletID() != rw.GetWalletID() {
			t.Fatalf("cut %s discovery: trading off", cut)
		}
		if !serverUp {
			dexServer(t, true)
			serverUp = true
		}

		shutdown(mgr)
		dir := filepath.Dir(mgr.params.RootDir)
		mgr, err = NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { shutdown(mgr) })
		if err := mgr.OpenWallets(hStartup); err != nil {
			t.Fatal(err)
		}
		w := mgr.WalletWithID(rw.GetWalletID()).(*dcr.Asset)
		w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
		if err := w.SpvSync(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the reopened wallet's sync", 2*time.Minute, w.IsSynced)
		// The new trading account holds the VAR bond's renewal reserve:
		// renewal turns on only then.
		h := &tradingHarness{mgr: mgr, w: w, acct: uint32(w.ReadInt32ConfigValueForKey(tradingAccountKey, -1))}
		h.fund(t, 1, 0)
		if err := mgr.StartTrading(hStartup, nil); err != nil {
			t.Fatal(err)
		}
		// The start returns before the resumed discovery does: in the app,
		// the VAR sync it waits for starts only once the start returns.
		if mgr.dex.turnOn.TryLock() {
			mgr.dex.turnOn.Unlock()
			t.Errorf("cut %s discovery: the start returned after the resumed discovery", cut)
		}
		// The resume holds the turn-on lock until discovery returns.
		waitFor(t, "the resumed discovery", 3*time.Minute, func() bool {
			if !mgr.dex.turnOn.TryLock() {
				return false
			}
			mgr.dex.turnOn.Unlock()
			return true
		})
		h.core = mgr.dex.core
		h.holdsAccount(t, "cut "+cut+" discovery, after the start")
		if ids := h.bondIDs(t); !slices.Contains(ids, bond[0]) {
			t.Errorf("cut %s discovery: core's bonds after the start %v, want %s", cut, ids, bond[0])
		}
		h.renewing(t, "cut "+cut+" discovery", mon.BipID)
		shutdown(mgr)
	}
}
