//go:build !android && !ios

package libwallet

import (
	"os"
	"path/filepath"
	"testing"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestFinishNativeWallets: a start finishing the DEX's BTC and LTC wallets
// moves aside a folder left by a creation cut short (files, no wallet stored)
// and creates the wallet again, for each coin the server lists; it leaves a
// stored wallet's folder alone even with its files broken, an unlisted coin's
// folder too, and every folder while core holds no VAR wallet.
func TestFinishNativeWallets(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	appPW := []byte(startup)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	dcrw := w.Internal().DCR
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	assetdb := filepath.Join(mgr.dexDir(), "assetdb")
	var c *core.Core
	stop := func() {
		if c != nil {
			mgr.stopCore(false)
			c = nil
		}
	}
	// start starts core and logs in; fresh drops core's database first, so
	// core holds no wallet (and has a new app seed); withVAR creates the VAR
	// wallet.
	start := func(fresh, withVAR bool) {
		t.Helper()
		stop()
		if fresh {
			if err := os.RemoveAll(filepath.Join(mgr.dexDir(), "dexc.db")); err != nil {
				t.Fatal(err)
			}
		}
		if c, err = mgr.startDEX(); err != nil {
			t.Fatal(err)
		}
		if fresh {
			if _, err := c.InitializeClient(appPW, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Login(appPW); err != nil {
			t.Fatal(err)
		}
		if withVAR {
			if err := c.CreateWallet(appPW, []byte(spend), &core.WalletForm{AssetID: mon.BipID, Type: mon.WalletTypeHost, Config: map[string]string{}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cutAside := func(sym string) []string {
		t.Helper()
		m, err := filepath.Glob(filepath.Join(assetdb, sym+"-cut-*"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	walletDB := func(folder string) string {
		t.Helper()
		m, err := filepath.Glob(filepath.Join(folder, "*", "wallet.db"))
		if err != nil || len(m) != 1 {
			t.Fatalf("wallet files in %s: %v, %v", folder, m, err)
		}
		return m[0]
	}
	held := func(step string, ids ...uint32) {
		t.Helper()
		for _, id := range ids {
			if c.WalletState(id) == nil {
				t.Errorf("%s: no %s wallet in core", step, dex.BipIDSymbol(id))
			}
		}
	}
	both := map[uint32]*dex.Asset{btc.BipID: {}, ltc.BipID: {}}
	syms := []string{"btc", "ltc"}

	// 1. Stored BTC and LTC wallets whose files then break: core holds both,
	// and their folders stay where they are.
	start(true, true)
	if err := createNativeWallets(c, appPW, both); err != nil {
		t.Fatal(err)
	}
	stop()
	for _, sym := range syms {
		if err := os.WriteFile(walletDB(filepath.Join(assetdb, sym)), []byte("not a database"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start(false, false)
	held("stored wallets with broken files", btc.BipID, ltc.BipID)
	if err := finishNativeWallets(c, appPW, mgr.dexDir(), both); err != nil {
		t.Fatal(err)
	}
	for _, sym := range syms {
		if m := cutAside(sym); len(m) != 0 {
			t.Fatalf("stored %s wallet with broken files moved aside to %v, want it left alone", sym, m)
		}
		if b, err := os.ReadFile(walletDB(filepath.Join(assetdb, sym))); err != nil || string(b) != "not a database" {
			t.Fatalf("stored %s wallet's files after the start: %q, %v, want them untouched", sym, b, err)
		}
	}

	// 2. Both folders, no wallet stored and no VAR wallet held, as when core
	// could not read its wallets back: nothing moves, the create refuses.
	start(true, false)
	if err := finishNativeWallets(c, appPW, mgr.dexDir(), both); err == nil {
		t.Fatal("start with no VAR wallet held: wallets created, want the cut's folders refused")
	}
	for _, sym := range syms {
		if m := cutAside(sym); len(m) != 0 {
			t.Fatalf("start with no VAR wallet held: moved aside %v, want nothing moved", m)
		}
	}

	// 3. A BTC creation cut short beside a stored LTC wallet: BTC's folder
	// moves aside with its files and BTC is created again; LTC's stays.
	start(true, true)
	if err := os.RemoveAll(filepath.Join(assetdb, "ltc")); err != nil {
		t.Fatal(err)
	}
	if err := createNativeWallets(c, appPW, map[uint32]*dex.Asset{ltc.BipID: {}}); err != nil {
		t.Fatal(err)
	}
	if err := finishNativeWallets(c, appPW, mgr.dexDir(), both); err != nil {
		t.Fatalf("start after a BTC creation cut short: %v, want the wallet created again", err)
	}
	held("start after a BTC creation cut short", btc.BipID, ltc.BipID)
	m := cutAside("btc")
	if len(m) != 1 {
		t.Fatalf("BTC folder left by the cut: moved aside to %v, want one folder", m)
	}
	if b, err := os.ReadFile(walletDB(m[0])); err != nil || string(b) != "not a database" {
		t.Errorf("the cut's files moved aside: %q, %v, want them kept", b, err)
	}
	if m := cutAside("ltc"); len(m) != 0 {
		t.Fatalf("stored LTC wallet beside a BTC cut: moved aside to %v, want it left alone", m)
	}

	// 4. An LTC creation cut short, BTC's folder there too but BTC not
	// listed: only LTC's folder moves, and LTC is created again.
	start(true, true)
	if err := finishNativeWallets(c, appPW, mgr.dexDir(), map[uint32]*dex.Asset{ltc.BipID: {}}); err != nil {
		t.Fatalf("start after an LTC creation cut short: %v, want the wallet created again", err)
	}
	held("start after an LTC creation cut short", ltc.BipID)
	if m := cutAside("ltc"); len(m) != 1 {
		t.Fatalf("LTC folder left by the cut: moved aside to %v, want one folder", m)
	}
	if m := cutAside("btc"); len(m) != 1 {
		t.Fatalf("BTC not listed: BTC folders moved aside %v, want only the earlier cut's", m)
	}

	// 5. A second BTC cut, LTC not listed: BTC's folder moves aside beside
	// the first cut's, LTC's stays.
	start(true, true)
	if err := finishNativeWallets(c, appPW, mgr.dexDir(), map[uint32]*dex.Asset{btc.BipID: {}}); err != nil {
		t.Fatalf("start after a second BTC cut: %v, want the wallet created again", err)
	}
	held("start after a second BTC cut", btc.BipID)
	if m := cutAside("btc"); len(m) != 2 {
		t.Fatalf("second BTC cut: moved aside to %v, want two folders", m)
	}
	if m := cutAside("ltc"); len(m) != 1 {
		t.Fatalf("LTC not listed: LTC folders moved aside %v, want only the earlier cut's", m)
	}

	// 6. LTC listed with no folder and no wallet stored: LTC is created and
	// nothing moves.
	start(true, true)
	if err := os.RemoveAll(filepath.Join(assetdb, "ltc")); err != nil {
		t.Fatal(err)
	}
	if err := finishNativeWallets(c, appPW, mgr.dexDir(), map[uint32]*dex.Asset{ltc.BipID: {}}); err != nil {
		t.Fatalf("start with no LTC folder: %v, want the wallet created", err)
	}
	held("start with no LTC folder", ltc.BipID)
	if m := cutAside("ltc"); len(m) != 1 {
		t.Fatalf("no LTC folder: LTC folders moved aside %v, want only the earlier cut's", m)
	}
}
