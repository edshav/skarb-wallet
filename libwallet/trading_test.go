//go:build !android && !ios

package libwallet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"github.com/monetarium/monetarium-wallet/wallet"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestTurnOnRefusedBeforeCore checks the turn-on refusals that need no DEX
// client: each leaves no DEX data, so a user who never turns trading on, or
// is refused, gets no core, no DEX database and no request from it.
func TestTurnOnRefusedBeforeCore(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	newMgr := func(net utils.NetworkType) (*AssetsManager, sharedW.Asset) {
		t.Helper()
		dir := t.TempDir()
		mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), net)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(mgr.Shutdown)
		w, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
		if err != nil {
			t.Fatal(err)
		}
		return mgr, w
	}
	refused := func(mgr *AssetsManager, what string, walletID int, spendPass, startupPass string, want error) {
		t.Helper()
		err := mgr.TurnOnTrading(walletID, spendPass, startupPass)
		if !errors.Is(err, want) && (err == nil || err.Error() != want.Error()) {
			t.Errorf("%s: turn-on %v, want %v", what, err, want)
		}
		if _, err := os.Stat(mgr.dexDir()); !os.IsNotExist(err) {
			t.Errorf("%s: DEX data at %s (%v)", what, mgr.dexDir(), err)
		}
		if mgr.TradingWalletID() != -1 {
			t.Errorf("%s: trading wallet %d, want none", what, mgr.TradingWalletID())
		}
	}

	// No VARDEX server on mainnet yet.
	mgr, w := newMgr(utils.Mainnet)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	if mgr.TradingAvailable() {
		t.Error("trading available on mainnet")
	}
	refused(mgr, "mainnet", w.GetWalletID(), spend, startup, ErrTradingNotAvailable)

	mgr, w = newMgr(utils.Simulation)
	if !mgr.TradingAvailable() {
		t.Error("trading not available on simnet")
	}
	refused(mgr, "no startup passphrase", w.GetWalletID(), spend, "", ErrStartupPassphraseRequired)
	if err := mgr.SetStartupPassphrase("1234", sharedW.PassphraseTypePin); err != nil {
		t.Fatal(err)
	}
	refused(mgr, "startup PIN", w.GetWalletID(), spend, "1234", ErrStartupPIN)
	if err := mgr.RemoveStartupPassphrase("1234"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	refused(mgr, "wrong startup passphrase", w.GetWalletID(), spend, "wrong", errors.New(utils.ErrInvalidPassphrase))
	refused(mgr, "wrong spending passphrase", w.GetWalletID(), "wrong", startup, errors.New(utils.ErrInvalidPassphrase))
	refused(mgr, "no such wallet", w.GetWalletID()+100, spend, startup, errors.New(utils.ErrNotExist))

	xpub, err := w.(interface {
		GetExtendedPubKey(int32) (string, error)
	}).GetExtendedPubKey(0)
	if err != nil {
		t.Fatal(err)
	}
	wo, err := mgr.CreateNewDCRWatchOnlyWallet("watch", xpub)
	if err != nil {
		t.Fatal(err)
	}
	refused(mgr, "watch-only", wo.GetWalletID(), spend, startup, ErrWatchOnly)
}

// TestVARDEXHosts checks that the testnet and simnet VARDEX servers have
// their self-signed TLS certificates in core's CertStore: core trusts only
// the system's CAs and that certificate, so it refuses a server without one.
func TestVARDEXHosts(t *testing.T) {
	for _, net := range []utils.NetworkType{utils.Testnet, utils.Simulation} {
		host := vardexHosts[net]
		if host == "" {
			t.Errorf("%s: no VARDEX server", net)
		} else if core.CertStore[dexNets[net]][host] == nil {
			t.Errorf("%s: no certificate for %s in core's CertStore", net, host)
		}
	}
}

// TestVARDEXTestnet reads the testnet VARDEX server's config over the
// network, so it runs only with SKARB_VARDEX_TESTNET=1.
func TestVARDEXTestnet(t *testing.T) {
	if os.Getenv("SKARB_VARDEX_TESTNET") != "1" {
		t.Skip("set SKARB_VARDEX_TESTNET=1 to reach the testnet VARDEX server")
	}
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if !mgr.TradingAvailable() {
		t.Fatal("trading not available on testnet")
	}
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	xc, err := c.GetDEXConfig(vardexHosts[utils.Testnet], nil)
	if err != nil {
		t.Fatal(err)
	}
	if xc.Markets["var_btc"] == nil {
		t.Errorf("no var_btc market; markets %v", xc.Markets)
	}
}

// TestTradingAccount checks the trading account's creation: a name another
// account holds is skipped, an account marked before its passphrase was set
// gets it at the next try, and a reused account must open with the spending
// passphrase given.
func TestTradingAccount(t *testing.T) {
	const spend = "spending pass"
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
	ctx := context.Background()
	dcrw := w.Internal().DCR

	if _, err := w.CreateNewAccount(tradingAccountName, spend); err != nil {
		t.Fatal(err)
	}
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	if name, _ := dcrw.AccountName(ctx, acct); name != tradingAccountName+" 2" {
		t.Errorf("trading account named %q, want %q", name, tradingAccountName+" 2")
	}
	if has, _ := dcrw.AccountHasPassphrase(ctx, acct); !has {
		t.Error("trading account has no passphrase of its own")
	}
	if again, err := tradingAccount(w, spend); err != nil || again != acct {
		t.Errorf("second call: account %d, %v; want %d", again, err, acct)
	}

	// Marked, with no passphrase of its own yet.
	bare, err := w.CreateNewAccount("bare", spend)
	if err != nil {
		t.Fatal(err)
	}
	w.SetInt32ConfigValueForKey(tradingAccountKey, bare)
	if got, err := tradingAccount(w, spend); err != nil || got != uint32(bare) {
		t.Fatalf("marked account: %d, %v; want %d", got, err, bare)
	}
	if has, _ := dcrw.AccountHasPassphrase(ctx, uint32(bare)); !has {
		t.Error("marked account still has no passphrase of its own")
	}

	// The spending passphrase changed after the account got its own.
	if err := w.ChangePrivatePassphraseForWallet(spend, "new pass", sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	if _, err := tradingAccount(w, "new pass"); err == nil {
		t.Error("account with the old passphrase accepted under the new spending passphrase")
	}
}

// TestSpendingPassphraseChange checks the change with trading off: the
// trading account gets the new passphrase and is left locked, one with no
// passphrase of its own yet is left as it is, a wallet without one changes
// alone, and a failure on the account changes the wallet back.
func TestSpendingPassphraseChange(t *testing.T) {
	const spend, spend2 = "spending pass", "new pass"
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	newWallet := func(name string) (*dcr.Asset, *wallet.Wallet) {
		t.Helper()
		a, err := mgr.CreateNewDCRWallet(name, spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
		if err != nil {
			t.Fatal(err)
		}
		return a.(*dcr.Asset), a.(*dcr.Asset).Internal().DCR
	}
	ctx := context.Background()
	change := func(w *dcr.Asset, old, new string) error {
		return mgr.ChangeSpendingPassphrase(w.GetWalletID(), old, new, "", sharedW.PassphraseTypePass)
	}
	opens := func(w *dcr.Asset, pass string) bool {
		_, err := w.DecryptSeed(pass)
		return err == nil
	}

	w, dcrw := newWallet("trading")
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	if err := change(w, "wrong", spend2); err == nil {
		t.Fatal("change with a wrong spending passphrase accepted")
	}
	if err := change(w, spend, spend2); err != nil {
		t.Fatal(err)
	}
	if unlocked, _ := dcrw.AccountUnlocked(ctx, acct); unlocked {
		t.Error("trading account left unlocked")
	}
	if !opens(w, spend2) || opens(w, spend) {
		t.Error("stored mnemonic not under the new passphrase")
	}
	if err := dcrw.UnlockAccount(ctx, acct, []byte(spend2)); err != nil {
		t.Errorf("trading account under the new passphrase: %v", err)
	}
	dcrw.LockAccount(ctx, acct)
	if err := dcrw.UnlockAccount(ctx, acct, []byte(spend)); err == nil {
		t.Error("trading account still opens with the old passphrase")
	}

	// The account's own passphrase out of step: the account refuses the
	// old one, and the wallet goes back to it.
	if err := dcrw.UnlockAccount(ctx, acct, []byte(spend2)); err != nil {
		t.Fatal(err)
	}
	if err := dcrw.SetAccountPassphrase(ctx, acct, []byte("other")); err != nil {
		t.Fatal(err)
	}
	dcrw.LockAccount(ctx, acct)
	if err := change(w, spend2, "third"); err == nil {
		t.Fatal("change accepted with the account out of step")
	}
	if !opens(w, spend2) || opens(w, "third") {
		t.Error("stored mnemonic not back under the old passphrase")
	}
	if err := dcrw.Unlock(ctx, []byte(spend2), nil); err != nil {
		t.Errorf("wallet not back under the old passphrase: %v", err)
	}
	dcrw.Lock()

	// Marked, with no passphrase of its own yet: left so.
	w2, dcrw2 := newWallet("bare")
	bare, err := w2.CreateNewAccount("bare", spend)
	if err != nil {
		t.Fatal(err)
	}
	w2.SetInt32ConfigValueForKey(tradingAccountKey, bare)
	if err := change(w2, spend, spend2); err != nil {
		t.Fatal(err)
	}
	if has, _ := dcrw2.AccountHasPassphrase(ctx, uint32(bare)); has {
		t.Error("account with no passphrase of its own got one")
	}

	// No trading account.
	w3, _ := newWallet("plain")
	if err := change(w3, spend, spend2); err != nil || !opens(w3, spend2) {
		t.Errorf("plain change: %v", err)
	}

	// The account unlocked on entry: left unlocked, under the new passphrase.
	w4, dcrw4 := newWallet("unlocked")
	acct4, err := tradingAccount(w4, spend)
	if err != nil {
		t.Fatal(err)
	}
	if err := dcrw4.UnlockAccount(ctx, acct4, []byte(spend)); err != nil {
		t.Fatal(err)
	}
	if err := change(w4, spend, spend2); err != nil {
		t.Fatal(err)
	}
	if unlocked, _ := dcrw4.AccountUnlocked(ctx, acct4); !unlocked {
		t.Error("trading account unlocked on entry left locked")
	}
	dcrw4.LockAccount(ctx, acct4)
	if err := dcrw4.UnlockAccount(ctx, acct4, []byte(spend2)); err != nil {
		t.Errorf("trading account unlocked on entry, under the new passphrase: %v", err)
	}
}

// TestTradingWalletPassphraseChange checks the trading wallet's change with
// the trading account locked on entry, as the settings dialog leaves it, with
// core running and not: the wallet, the account and core's stored password
// move to the new passphrase; a change given a wrong startup passphrase then
// leaves all three on it. No VARDEX server: core is set up by hand.
func TestTradingWalletPassphraseChange(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "core running", false: "core not running"}[running], func(t *testing.T) {
			const spend, spend2, spend3, startup = "spending pass", "new pass", "third pass", "startup pass"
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
			ctx := context.Background()
			dcrw := w.Internal().DCR
			acct, err := tradingAccount(w, spend)
			if err != nil {
				t.Fatal(err)
			}
			mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
			c, err := mgr.startDEX()
			if err != nil {
				t.Fatal(err)
			}
			appPW := []byte(startup)
			if _, err := c.InitializeClient(appPW, nil); err != nil {
				t.Fatal(err)
			}
			if err := c.Login(appPW); err != nil {
				t.Fatal(err)
			}
			if err := c.CreateWallet(appPW, []byte(spend), &core.WalletForm{AssetID: mon.BipID, Type: mon.WalletTypeHost, Config: map[string]string{}}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, w.GetWalletID()); err != nil {
				t.Fatal(err)
			}
			if !running {
				mgr.stopCore(false)
			}
			// The dialog's check of the current passphrase locks every account.
			if err := w.UnlockWallet(spend); err != nil {
				t.Fatal(err)
			}
			w.LockWallet()

			// on checks the wallet, the account and core's stored password
			// open with pass and not with not.
			on := func(when, pass, not string) {
				t.Helper()
				if _, err := w.DecryptSeed(pass); err != nil {
					t.Errorf("%s: stored mnemonic under %q: %v", when, pass, err)
				}
				if _, err := w.DecryptSeed(not); err == nil {
					t.Errorf("%s: stored mnemonic opens with %q", when, not)
				}
				if unlocked, _ := dcrw.AccountUnlocked(ctx, acct); unlocked {
					dcrw.LockAccount(ctx, acct)
				}
				if err := dcrw.UnlockAccount(ctx, acct, []byte(not)); err == nil {
					t.Errorf("%s: trading account opens with %q", when, not)
				}
				if err := dcrw.UnlockAccount(ctx, acct, []byte(pass)); err != nil {
					t.Errorf("%s: trading account under %q: %v", when, pass, err)
				}
				dcrw.LockAccount(ctx, acct)
				if _, err := mgr.withDEX(func(c *core.Core) error { return c.OpenWallet(mon.BipID, appPW) }); err != nil {
					t.Errorf("%s: core unlocking the account with its stored password: %v", when, err)
				}
				if !running {
					dcrw.LockAccount(ctx, acct)
				}
			}

			if err := mgr.ChangeSpendingPassphrase(w.GetWalletID(), spend, spend2, startup, sharedW.PassphraseTypePass); err != nil {
				t.Fatalf("change: %v", err)
			}
			// With core running, its refresh leaves the account unlocked, as
			// while trading runs; else the account is locked again.
			if unlocked, _ := dcrw.AccountUnlocked(ctx, acct); unlocked != running {
				t.Errorf("trading account unlocked %v after the change, want %v", unlocked, running)
			}
			on("after the change", spend2, spend)

			// Another wallet with a trading account: its change leaves the
			// DEX's password and wallet alone.
			a2, err := mgr.CreateNewDCRWallet("other", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
			if err != nil {
				t.Fatal(err)
			}
			w2 := a2.(*dcr.Asset)
			if _, err := tradingAccount(w2, spend); err != nil {
				t.Fatal(err)
			}
			if err := mgr.ChangeSpendingPassphrase(w2.GetWalletID(), spend, spend3, startup, sharedW.PassphraseTypePass); err != nil {
				t.Fatalf("other wallet's change: %v", err)
			}
			on("after another wallet's change", spend2, spend3)

			// The trading wallet's account mark gone: refused, nothing changed.
			w.DeleteUserConfigValueForKey(tradingAccountKey)
			if err := mgr.ChangeSpendingPassphrase(w.GetWalletID(), spend2, spend3, startup, sharedW.PassphraseTypePass); !errors.Is(err, ErrTradingWalletUnusable) {
				t.Errorf("change with no account mark: %v, want %v", err, ErrTradingWalletUnusable)
			}
			w.SetInt32ConfigValueForKey(tradingAccountKey, int32(acct))
			on("after the refused change with no mark", spend2, spend3)
			if err := mgr.ChangeSpendingPassphrase(w.GetWalletID(), spend2, spend3, "wrong startup pass", sharedW.PassphraseTypePin); err == nil {
				t.Fatal("change with a wrong startup passphrase accepted")
			}
			on("after the refused change", spend2, spend3)
			if got := w.GetPrivatePassphraseType(); got != sharedW.PassphraseTypePass {
				t.Errorf("passphrase type after the refused change: %d", got)
			}
		})
	}
}

// TestStartTradingPasswordMismatch checks a start after a crash in a spending
// passphrase change, with the wallet and the trading account on the new
// passphrase and the DEX's stored password on the old: it fails as a mismatch,
// a wrong startup passphrase does not, and another change repairs it.
func TestStartTradingPasswordMismatch(t *testing.T) {
	const spend, spend2, spend3, startup = "spending pass", "new pass", "third pass", "startup pass"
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
	dcrw := w.Internal().DCR
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	appPW := []byte(startup)
	if _, err := c.InitializeClient(appPW, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Login(appPW); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateWallet(appPW, []byte(spend), &core.WalletForm{AssetID: mon.BipID, Type: mon.WalletTypeHost, Config: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, w.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	// Another VAR unlock failure is not a mismatch: the VAR wallet disabled.
	if err := c.ToggleWalletStatus(mon.BipID, true); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	if err := mgr.StartTrading(startup, nil); err == nil || errors.Is(err, ErrTradingPasswordMismatch) {
		t.Errorf("start with the VAR wallet disabled: %v, want another error", err)
	}
	if c, err = mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	if err := c.ToggleWalletStatus(mon.BipID, false); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	dcrw.LockAccount(context.Background(), acct)

	// The crash: the wallet and the account changed, the DEX's step not run.
	if err := w.ChangePrivatePassphraseForWallet(spend, spend2, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	if _, err := setAccountPassphrase(w, acct, spend, spend2); err != nil {
		t.Fatal(err)
	}

	if err := mgr.StartTrading("wrong startup pass", nil); err == nil || errors.Is(err, ErrTradingPasswordMismatch) {
		t.Errorf("start with a wrong startup passphrase: %v, want another error", err)
	}
	if err := mgr.StartTrading(startup, nil); !errors.Is(err, ErrTradingPasswordMismatch) {
		t.Fatalf("start after the crash: %v, want %v", err, ErrTradingPasswordMismatch)
	}
	if err := mgr.ChangeSpendingPassphrase(w.GetWalletID(), spend2, spend3, startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatalf("repairing change: %v", err)
	}
	if err := mgr.StartTrading(startup, nil); err != nil {
		t.Fatalf("start after the repairing change: %v", err)
	}
}

// TestStartTradingOff checks a start with trading off: no DEX client, no DEX
// data.
func TestStartTradingOff(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.StartTrading("any", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mgr.dexDir()); !os.IsNotExist(err) {
		t.Errorf("DEX data at %s (%v)", mgr.dexDir(), err)
	}
	if mgr.dex.core != nil {
		t.Error("core running with trading off")
	}
}

// TestStartupPassphraseGuards checks the startup passphrase while it is the
// DEX client's password: removing it and switching to a PIN are refused, and
// a change changes the DEX client's password too, and repeating a change cut
// short repairs it. Without DEX data, removal goes ahead as before.
func TestStartupPassphraseGuards(t *testing.T) {
	const old, next = "startup pass", "new startup pass"
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(old, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RemoveStartupPassphrase(old); err != nil {
		t.Fatalf("removal with no DEX data: %v", err)
	}
	if err := mgr.SetStartupPassphrase(old, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}

	// Core initialized, as by a turn-on, then stopped: the guards start it.
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(old), nil); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)

	if err := mgr.RemoveStartupPassphrase(old); !errors.Is(err, ErrStartupPassphraseInUse) {
		t.Errorf("removal: %v, want %v", err, ErrStartupPassphraseInUse)
	}
	if err := mgr.ChangeStartupPassphrase(old, "1234", sharedW.PassphraseTypePin); !errors.Is(err, ErrStartupPIN) {
		t.Errorf("switch to a PIN: %v, want %v", err, ErrStartupPIN)
	}
	if err := mgr.VerifyStartupPassphrase(old); err != nil {
		t.Errorf("refused changes changed the startup passphrase: %v", err)
	}

	if err := mgr.ChangeStartupPassphrase(old, next, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	if err := mgr.VerifyStartupPassphrase(next); err != nil {
		t.Errorf("new startup passphrase: %v", err)
	}
	_, err = mgr.withDEX(func(c *core.Core) error {
		if err := c.Login([]byte(old)); err == nil {
			t.Error("DEX client still takes the old password")
		}
		return c.Login([]byte(next))
	})
	if err != nil {
		t.Errorf("DEX login with the new password: %v", err)
	}

	// A change cut short after the DEX client took the new password, before
	// Skarb stored it: repeating it in Settings repairs the split.
	const third = "third startup pass"
	if _, err := mgr.withDEX(func(c *core.Core) error {
		return c.ChangeAppPass([]byte(next), []byte(third))
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ChangeStartupPassphrase(next, third, sharedW.PassphraseTypePass); err != nil {
		t.Fatalf("repeating a change cut short: %v", err)
	}
	if err := mgr.VerifyStartupPassphrase(third); err != nil {
		t.Errorf("startup passphrase after the repair: %v", err)
	}
	if _, err := mgr.withDEX(func(c *core.Core) error { return c.Login([]byte(third)) }); err != nil {
		t.Errorf("DEX login after the repair: %v", err)
	}
}

// TestTicketsRefusedFromTradingAccount: with trading on, a ticket purchase
// and the ticket buyer are refused for the trading account and only for it;
// with trading off a purchase is not refused for trading's sake. Core need not
// run. The buyer is only started where it must be refused before it runs: it
// needs a synced wallet.
func TestTicketsRefusedFromTradingAccount(t *testing.T) {
	const spend = "spending pass"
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
	buyer := func(account uint32) error {
		w.SetAutoTicketsBuyerConfig("", int32(account), 0)
		return w.StartTicketBuyer(spend)
	}
	purchase := func(account uint32) error {
		_, err := w.PurchaseTickets(int32(account), 1, "", spend, nil)
		return err
	}

	// Trading off: no refusal for trading (the purchase fails for want of funds).
	if err := purchase(acct); errors.Is(err, ErrTradingAccountTickets) {
		t.Error("purchase refused for trading with trading off")
	}

	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, w.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	if err := purchase(acct); !errors.Is(err, ErrTradingAccountTickets) {
		t.Errorf("purchase from the trading account: %v, want %v", err, ErrTradingAccountTickets)
	}
	if err := buyer(acct); !errors.Is(err, ErrTradingAccountTickets) {
		t.Errorf("ticket buyer on the trading account: %v, want %v", err, ErrTradingAccountTickets)
	}
	if err := purchase(0); errors.Is(err, ErrTradingAccountTickets) {
		t.Error("purchase from the default account refused for trading")
	}
}
