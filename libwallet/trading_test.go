//go:build !android && !ios

package libwallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	dbtest "decred.org/dcrdex/client/db/test"
	"decred.org/dcrdex/dex"
	"github.com/decred/slog"
	"github.com/monetarium/monetarium-node/cointype"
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
		err := mgr.TurnOnTrading(walletID, spendPass, startupPass, nil)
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

// noServer points the simnet VARDEX host where nothing listens, for a test
// that must not reach the dex harness's server when it runs.
func noServer(t *testing.T) {
	host := vardexHosts[utils.Simulation]
	vardexHosts[utils.Simulation] = "127.0.0.1:1"
	t.Cleanup(func() { vardexHosts[utils.Simulation] = host })
}

// TestTurnOnServerOutOfReach: a turn-on refused because the VARDEX server is
// out of reach removes the DEX data it made while core was uninitialized, so
// no start or startup password change starts core for it, and keeps the data
// of a turn-on cut short after core was initialized, which a turn-on resumes.
func TestTurnOnServerOutOfReach(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	noServer(t)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	outOfReach := func(what string, wantData bool) {
		t.Helper()
		if err := mgr.TurnOnTrading(a.GetWalletID(), spend, startup, nil); err == nil {
			t.Fatalf("%s: turn-on passed with the server out of reach", what)
		} else if strings.Contains(err.Error(), "no config from the server") {
			// A read that fails keeps its own error.
			t.Errorf("%s: turn-on with the server out of reach: %v, want the read's own error", what, err)
		}
		if mgr.TradingWalletID() != -1 || mgr.dex.core != nil {
			t.Errorf("%s: trading on or core running after the refusal", what)
		}
		if _, err := os.Stat(mgr.dexDir()); (err == nil) != wantData {
			t.Errorf("%s: DEX data there %v, want %v", what, err == nil, wantData)
		}
	}
	outOfReach("core uninitialized", false)

	// A turn-on cut short after core was initialized from this wallet's seed.
	seed, err := mgr.DEXAppSeed(a.GetWalletID(), spend)
	if err != nil {
		t.Fatal(err)
	}
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(startup), &seed); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	outOfReach("turn-on cut short", true)
}

// storedAccount returns a manager with a wallet, its trading data's core
// initialized from that wallet's seed and holding ai for the VARDEX host, where
// nothing listens, and trading off.
func storedAccount(t *testing.T, spend, startup string, ai *db.AccountInfo, disabled bool) (*AssetsManager, *dcr.Asset) {
	t.Helper()
	// A real certificate: core drops an account whose own does not parse.
	ai.Cert = core.CertStore[dexNets[utils.Simulation]][vardexHosts[utils.Simulation]]
	noServer(t)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := mgr.DEXAppSeed(a.GetWalletID(), spend)
	if err != nil {
		t.Fatal(err)
	}
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(startup), &seed); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	d, err := bolt.NewDB(filepath.Join(mgr.dexDir(), "dexc.db"), dex.Disabled, bolt.Opts{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.(*bolt.BoltDB).Close()
	ai.Host = vardexHosts[utils.Simulation]
	if err := d.CreateAccount(ai); err != nil {
		t.Fatal(err)
	}
	if disabled {
		if err := d.ToggleAccountStatus(ai.Host, true); err != nil {
			t.Fatal(err)
		}
	}
	return mgr, a.(*dcr.Asset)
}

// TestTurnOnDisabledAccount: core never connects a disabled VARDEX account, so
// a turn-on with one goes on without the server's config, and leaves the BTC
// and LTC wallets to a start once the account is enabled.
func TestTurnOnDisabledAccount(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	mgr, w := storedAccount(t, spend, startup, dbtest.RandomAccountInfo(), true)
	// The turn-on ends in discovery's wait for the VAR wallet's sync, which a
	// wallet with no network never ends: the test stops core there.
	var reached sync.Once
	err := mgr.TurnOnTrading(w.GetWalletID(), spend, startup, func(p TradingProgress) {
		if p.Stage != TradingStageSync {
			return
		}
		reached.Do(func() {
			c := mgr.dex.core
			if mgr.TradingWalletID() != w.GetWalletID() || c.WalletState(mon.BipID) == nil {
				t.Errorf("turn-on with a disabled account: trading wallet %d, want %d with a VAR wallet in core", mgr.TradingWalletID(), w.GetWalletID())
			}
			if x, err := c.Exchange(vardexHosts[utils.Simulation]); err != nil || !x.Disabled {
				t.Errorf("turn-on with a disabled account: account %+v, %v; want it still disabled", x, err)
			}
			go mgr.stopCore(false)
		})
	})
	if err == nil || !strings.Contains(err.Error(), "stopped while its wallets synced") {
		t.Fatalf("turn-on with a disabled account: %v; want it to reach the wait for the syncs", err)
	}
}

// TestViewOnlyServerOutOfReach: a start with the server out of reach connects
// the view-only record core holds with no config. With no account there is no
// bond to keep, so the trading account sends and the reset check passes.
func TestViewOnlyServerOutOfReach(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	mgr, w := storedAccount(t, spend, startup, &db.AccountInfo{DEXPubKey: dbtest.RandomAccountInfo().DEXPubKey}, false)
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	dcrw := w.Internal().DCR
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Login([]byte(startup)); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateWallet([]byte(startup), []byte(spend), &core.WalletForm{AssetID: mon.BipID, Type: mon.WalletTypeHost, Config: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, w.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	// A turn-on that finished: a start's discovery would hold the turn-on
	// lock, which refuses the reset check.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingDiscoveredKey, true); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	var waited time.Duration
	realSleep := sleep
	sleep = func(d time.Duration, _ <-chan struct{}) { waited += d }
	t.Cleanup(func() { sleep = realSleep })
	if err := mgr.StartTrading(startup, nil); err != nil {
		t.Fatal(err)
	}
	if waited != 30*time.Second {
		t.Errorf("start with no BTC or LTC wallet waited %v for the server's config, want it to give up after 30s", waited)
	}
	if x, err := mgr.dex.core.Exchange(vardexHosts[utils.Simulation]); err != nil || len(x.Assets) != 0 {
		t.Fatalf("view-only record, the server out of reach: %+v, %v; want it with no config", x, err)
	}
	if err := (tradingGuard{mgr: mgr, w: w}).CheckSend(acct, cointype.CoinTypeVAR, 0); err != nil {
		t.Errorf("send check with no account: %v", err)
	}
	if dust, err := mgr.CheckTradingReset(startup); err != nil || dust != nil {
		t.Errorf("reset check with no account: %v, %v", dust, err)
	}
}

// TestLogStages: each stage is logged once as it begins, however often it is
// reported, and every report reaches the caller's progress, if it gave one.
func TestLogStages(t *testing.T) {
	var logged bytes.Buffer
	prev := log
	UseLogger(slog.NewBackend(&logged).Logger("TEST"))
	t.Cleanup(func() { UseLogger(prev) })
	var got int
	for _, progress := range []func(TradingProgress){func(TradingProgress) { got++ }, nil} {
		logged.Reset()
		report := logStages(progress)
		for _, stage := range []string{TradingStageLogin, TradingStageCredentials, TradingStageCredentials, TradingStageLogin} {
			report(TradingProgress{Stage: stage})
		}
		if n := strings.Count(logged.String(), "Trading progress: "); n != 3 {
			t.Errorf("%d stage lines, want 3:\n%s", n, logged.String())
		}
	}
	if got != 4 {
		t.Errorf("%d reports reached progress, want 4", got)
	}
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
	noServer(t) // started by hand, with no BTC or LTC wallet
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

// TestResetTrading checks the reset of the trading data in each state core's
// data can be in, without a VARDEX server, and the trading wallet's delete
// through it.
func TestResetTrading(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	// Started by hand with trading on: a start that reaches the server
	// would create BTC and LTC wallets, and the reset's checks would be
	// refused until they synced.
	noServer(t)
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
	appPW := []byte(startup)
	data := func(what string, want bool) {
		t.Helper()
		if _, err := os.Stat(mgr.dexDir()); (err == nil) != want {
			t.Errorf("%s: DEX data there %v, want %v", what, err == nil, want)
		}
	}
	inUse := func(what string, want bool) {
		t.Helper()
		if got, err := mgr.TradingDataInUse(); err != nil || got != want {
			t.Errorf("%s: trading data in use %v (%v), want %v", what, got, err, want)
		}
	}

	// No DEX data.
	if dust, err := mgr.CheckTradingReset("any"); err != nil || dust != nil {
		t.Errorf("check with no DEX data: %v, %v", dust, err)
	}
	data("check with no DEX data", false)
	mgr.dex.turnOn.Lock()
	inUse("during a turn-on", true)
	mgr.dex.turnOn.Unlock()
	if err := mgr.ResetTrading("any"); err != nil {
		t.Errorf("reset with no DEX folder: %v", err)
	}
	// A folder with no database in it, such as BTC and LTC wallets left
	// behind, goes with the reset.
	if err := os.MkdirAll(filepath.Join(mgr.dexDir(), "assetdb"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ResetTrading("any"); err != nil {
		t.Errorf("reset with no DEX data: %v", err)
	}
	if _, err := os.Stat(mgr.dexDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reset with no DEX database left its folder: %v", err)
	}
	inUse("no DEX data", false)

	// A database without credentials, as a VARDEX server out of reach at
	// turn-on leaves: deleted with no login.
	if _, err := mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	inUse("no credentials", false)
	if _, err := mgr.CheckTradingReset("wrong"); err != nil {
		t.Errorf("check of a database without credentials: %v", err)
	}
	data("check of a database without credentials", true)
	if err := mgr.ResetTrading("wrong"); err != nil {
		t.Errorf("reset of a database without credentials: %v", err)
	}
	data("reset of a database without credentials", false)

	// A turn-on cut short after core was initialized.
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient(appPW, nil); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	inUse("turn-on cut short", true)
	if _, err := mgr.CheckTradingReset("wrong"); err == nil {
		t.Error("check with a wrong startup passphrase passed")
	}
	if _, err := mgr.CheckTradingReset(startup); err != nil {
		t.Errorf("check of a turn-on cut short: %v", err)
	}
	if mgr.dex.core == nil {
		t.Error("the check that passed stopped core, want it kept for the reset")
	}
	if err := mgr.ResetTrading("wrong"); err == nil {
		t.Error("reset with a wrong startup passphrase passed")
	}
	if mgr.dex.core == nil {
		t.Error("a reset with a wrong startup passphrase stopped core, want it kept: a cancel an earlier check sent may wait for its preimage")
	}
	data("reset with a wrong startup passphrase", true)
	mgr.dex.turnOn.Lock()
	if err := mgr.ResetTrading(startup); !errors.Is(err, ErrTradingTurningOn) {
		t.Errorf("reset during a turn-on: %v, want %v", err, ErrTradingTurningOn)
	}
	// The wallet a turn-on is setting up is not marked yet: its delete
	// waits too.
	if err := mgr.DeleteWallet(w.GetWalletID(), spend, ""); !errors.Is(err, ErrTradingTurningOn) || mgr.WalletWithID(w.GetWalletID()) == nil {
		t.Errorf("delete during a turn-on: %v, want %v", err, ErrTradingTurningOn)
	}
	mgr.dex.turnOn.Unlock()
	data("reset during a turn-on", true)
	if err := mgr.ResetTrading(startup); err != nil {
		t.Errorf("reset of a turn-on cut short: %v", err)
	}
	data("reset of a turn-on cut short", false)
	inUse("after the reset", false)
	if got := w.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != int32(acct) {
		t.Errorf("trading account after the reset %d, want %d", got, acct)
	}

	// Trading on, the wallet handed over as a turn-on does: the reset
	// hands over none.
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	if c, err = mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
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
	// A turn-on that finished: its discovery returned, so no start resumes it.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingDiscoveredKey, true); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	// After a start that went on without trading: no login, so no bond check.
	if err := mgr.ResetTrading(startup); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("reset without trading running: %v, want %v", err, ErrTradingNotRunning)
	}
	if err := mgr.DeleteWallet(w.GetWalletID(), spend, startup); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("delete without trading running: %v, want %v", err, ErrTradingNotRunning)
	}
	data("reset without trading running", true)
	if err := mgr.StartTrading(startup, nil); err != nil {
		t.Fatal(err)
	}
	if dust, err := mgr.CheckTradingReset(startup); err != nil || dust != nil {
		t.Errorf("check with trading on: %v, %v", dust, err)
	}
	// A BTC wallet core created, its folder there, but did not open.
	if err := os.MkdirAll(filepath.Join(mgr.dexDir(), "assetdb", "btc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if dust, err := mgr.CheckTradingReset(startup); err != nil || len(dust) != 1 || dust[0] != (TradingCoin{Symbol: "BTC", Unread: true}) {
		t.Errorf("check with a BTC wallet core did not open: %v, %v; want it unread", dust, err)
	}
	if mgr.dex.core == nil {
		t.Error("core stopped by a check")
	} else if st := mgr.dex.core.WalletState(mon.BipID); st == nil || !st.Open {
		t.Error("a check logged core out: its VAR wallet is locked")
	}
	other, err := mgr.CreateNewDCRWallet("other", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteWallet(other.GetWalletID(), spend, ""); err != nil {
		t.Errorf("delete of another wallet: %v", err)
	}
	data("delete of another wallet", true)
	if err := mgr.DeleteWallet(w.GetWalletID(), "wrong", startup); err == nil {
		t.Error("delete with a wrong spending passphrase passed")
	}
	// The wallet's delete takes the passphrase as typed: a trailing space
	// the reset's check let through would reset, then fail the delete.
	if err := mgr.DeleteWallet(w.GetWalletID(), spend+" ", startup); err == nil {
		t.Error("delete with a trailing space passed")
	}
	data("delete with a trailing space", true)
	if err := mgr.DeleteWallet(w.GetWalletID(), spend, "wrong"); err == nil {
		t.Error("delete with a wrong startup passphrase passed")
	}
	if !w.IsLocked() {
		t.Error("a refused delete left the wallet unlocked")
	}
	data("refused deletes", true)
	if mgr.TradingWalletID() != w.GetWalletID() || mgr.WalletWithID(w.GetWalletID()) == nil {
		t.Fatal("refused deletes changed the trading wallet")
	}
	// A bond core stored after the reset's last read, as a post under way
	// does, is found once core has stopped: the delete is refused, and
	// trading starts again so core can refund it.
	late := dbtest.RandomAccountInfo()
	late.Bonds = []*db.Bond{{AssetID: mon.BipID, CoinID: []byte{1}, Amount: 1e8, LockTime: 2e9}}
	storeLate := func(d db.DB) error {
		if err := d.CreateAccount(late); err != nil {
			return err
		}
		return d.ToggleAccountStatus(late.Host, true)
	}
	withDB := func(fn func(db.DB) error) {
		t.Helper()
		d, err := bolt.NewDB(filepath.Join(mgr.dexDir(), "dexc.db"), dex.Disabled, bolt.Opts{})
		if err != nil {
			t.Fatal(err)
		}
		defer d.(*bolt.BoltDB).Close()
		if err := fn(d); err != nil {
			t.Fatal(err)
		}
	}
	var blocked *TradingResetBlockedError
	t.Cleanup(func() { resetCoreStopped = nil })
	resetCoreStopped = func() { withDB(storeLate) }
	err = mgr.DeleteWallet(w.GetWalletID(), spend, startup)
	resetCoreStopped = nil
	if !errors.As(err, &blocked) || len(blocked.Bonds) != 1 || blocked.Bonds[0] != (TradingBond{Symbol: "VAR", Atoms: 1e8, RefundAfter: time.Unix(2e9, 0)}) || !blocked.Disabled {
		t.Fatalf("delete with a bond stored after the last read: %v, want it refused for that bond, of a disabled account", err)
	}
	data("delete refused for a late bond", true)
	if mgr.WalletWithID(w.GetWalletID()) == nil || mgr.TradingWalletID() != w.GetWalletID() {
		t.Fatal("the delete refused for a late bond left no trading wallet")
	}
	if mgr.dex.core == nil {
		t.Fatal("trading not started again after the refusal for a late bond")
	}
	// Refunded, it no longer refuses.
	mgr.stopCore(false)
	withDB(func(d db.DB) error { return d.BondRefunded(late.Host, mon.BipID, []byte{1}) })
	if err := mgr.StartTrading(startup, nil); err != nil {
		t.Fatal(err)
	}

	// Core's database unreadable after the stop: the delete fails and keeps
	// everything.
	dbPath := filepath.Join(mgr.dexDir(), "dexc.db")
	fi, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	resetCoreStopped = func() {
		if err := os.Chmod(dbPath, 0); err != nil {
			t.Error(err)
		}
	}
	err = mgr.DeleteWallet(w.GetWalletID(), spend, startup)
	resetCoreStopped = nil
	_ = os.Chmod(dbPath, fi.Mode()) // gone if the delete went ahead, as data says
	data("delete with core's database unreadable", true)
	if err == nil || errors.As(err, &blocked) {
		t.Fatalf("delete with core's database unreadable after the stop: %v, want the read's error", err)
	}
	if mgr.WalletWithID(w.GetWalletID()) == nil || mgr.TradingWalletID() != w.GetWalletID() {
		t.Fatal("the delete with core's database unreadable left no trading wallet")
	}
	if err := mgr.StartTrading(startup, nil); err != nil {
		t.Fatal(err)
	}

	// What a removal stopped midway left behind goes with the next one.
	if err := os.MkdirAll(mgr.dexDir()+".deleted-1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteWallet(w.GetWalletID(), spend, startup); err != nil {
		t.Fatalf("delete of the trading wallet: %v", err)
	}
	data("delete of the trading wallet", false)
	if mgr.TradingWalletID() != -1 || mgr.dex.core != nil || mgr.WalletWithID(w.GetWalletID()) != nil {
		t.Error("trading wallet, core or wallet left after the delete")
	}
	if left, _ := filepath.Glob(mgr.dexDir() + ".deleted-*"); len(left) > 0 {
		t.Errorf("deleted DEX data left at %v", left)
	}
}

// TestStartTradingOff checks a start with trading off: no DEX client, no DEX
// data, the turn-on lock free, also after a start that fails.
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
	if !mgr.dex.turnOn.TryLock() {
		t.Error("the turn-on lock held after a start with trading off")
	}
	mgr.dex.turnOn.Unlock() // freed either way: the cleanup's Shutdown waits for it

	// A trading wallet no longer there: the start fails and frees the lock.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, 999); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading("any", nil); !errors.Is(err, ErrTradingWalletUnusable) {
		t.Errorf("a start with the trading wallet gone: %v, want %v", err, ErrTradingWalletUnusable)
	}
	if !mgr.dex.turnOn.TryLock() {
		t.Error("the turn-on lock held after a failed start")
	}
	mgr.dex.turnOn.Unlock()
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
	// A change or removal releases the turn-on lock once it is stored.
	released := func(what string) {
		t.Helper()
		if !mgr.dex.turnOn.TryLock() {
			t.Fatalf("%s left the turn-on lock held", what)
		}
		mgr.dex.turnOn.Unlock()
	}
	if err := mgr.SetStartupPassphrase(old, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	released("setting a startup passphrase")
	// A turn-on running: any change waits for none, it is refused.
	refusedDuringTurnOn := func(what string) {
		t.Helper()
		mgr.dex.turnOn.Lock()
		// A change that waits for the lock fails here, not as a hang.
		within := func(fn func() error) error {
			res := make(chan error, 1)
			go func() { res <- fn() }()
			select {
			case err := <-res:
				return err
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: a startup passphrase change waited for the turn-on", what)
				return nil
			}
		}
		defer mgr.dex.turnOn.Unlock()
		if err := within(func() error { return mgr.ChangeStartupPassphrase(old, next, sharedW.PassphraseTypePass) }); !errors.Is(err, ErrTradingTurningOn) {
			t.Errorf("%s: change during a turn-on: %v, want %v", what, err, ErrTradingTurningOn)
		}
		if err := within(func() error { return mgr.RemoveStartupPassphrase(old) }); !errors.Is(err, ErrTradingTurningOn) {
			t.Errorf("%s: removal during a turn-on: %v, want %v", what, err, ErrTradingTurningOn)
		}
		if err := mgr.VerifyStartupPassphrase(old); err != nil {
			t.Errorf("%s: refused changes changed the startup passphrase: %v", what, err)
		}
	}
	refusedDuringTurnOn("no DEX data")
	// A change holds the lock until its caller stored it or undid it.
	if _, unlock, err := mgr.guardStartupChange(old, next, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	} else {
		if mgr.dex.turnOn.TryLock() {
			mgr.dex.turnOn.Unlock()
			t.Error("the guard returned without the turn-on lock, want it held until unlock")
		}
		unlock()
	}
	if err := mgr.RemoveStartupPassphrase(old); err != nil {
		t.Fatalf("removal with no DEX data: %v", err)
	}
	released("a removal")
	if err := mgr.SetStartupPassphrase(old, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	released("setting a startup passphrase again")

	// Core initialized, as by a turn-on, then stopped: the guards start it.
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(old), nil); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	refusedDuringTurnOn("core initialized")
	if _, err := mgr.withDEX(func(c *core.Core) error { return c.Login([]byte(old)) }); err != nil {
		t.Errorf("DEX login after the refusals: %v", err)
	}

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
	if !mgr.dex.turnOn.TryLock() {
		t.Fatal("a change left the turn-on lock held")
	}
	mgr.dex.turnOn.Unlock()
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

// The wipe tests make one manager each: a newer manager's log file would
// leave an older one's open, which Windows then cannot clean up.

func newWipeMgr(t *testing.T) *AssetsManager {
	t.Helper()
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	return mgr
}

// wipeWithin bounds a wipe, so one that waits for good fails the test rather
// than hanging it.
func wipeWithin(t *testing.T, what string, mgr *AssetsManager) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- mgr.WipeNetworkData() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Errorf("%s: the wipe still blocked 10 s later, want it to return", what)
		return errors.New("blocked")
	}
}

// wipeErrIs is whether err is want and none of the wipe's other errors,
// which the settings page tells apart.
func wipeErrIs(err, want error) bool {
	for _, other := range []error{ErrTradingTurningOn, ErrTradingDataExists, ErrTradingDataCheck, ErrShutDown} {
		if other != want && errors.Is(err, other) {
			return false
		}
	}
	return errors.Is(err, want)
}

func wipeLeft(t *testing.T, what, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("%s: %s gone: %v", what, path, err)
	}
}

// TestWipeNetworkData: the wipe of the network's data is refused while a
// turn-on runs and while core holds credentials, and leaves the data then.
func TestWipeNetworkData(t *testing.T) {
	const startup = "startup pass"
	mgr := newWipeMgr(t)
	mgr.dex.turnOn.Lock()
	if err := wipeWithin(t, "wipe during a turn-on", mgr); !wipeErrIs(err, ErrTradingTurningOn) {
		t.Errorf("wipe during a turn-on: %v, want %v", err, ErrTradingTurningOn)
	}
	mgr.dex.turnOn.Unlock()
	wipeLeft(t, "wipe during a turn-on", mgr.RootDir())

	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(startup), nil); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	if err := wipeWithin(t, "wipe with core initialized", mgr); !wipeErrIs(err, ErrTradingDataExists) {
		t.Errorf("wipe with core initialized: %v, want %v", err, ErrTradingDataExists)
	}
	wipeLeft(t, "wipe with core initialized", mgr.dexDir())
	if !mgr.dex.turnOn.TryLock() {
		t.Fatal("a refused wipe left the turn-on lock held")
	}
	mgr.dex.turnOn.Unlock()
}

// TestWipeCheckFails: a check that fails, on a database core cannot open,
// keeps the data and does not read as a failed removal, after which Settings
// exits.
func TestWipeCheckFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("neither Windows nor root takes the mode that makes the database unreadable")
	}
	mgr := newWipeMgr(t)
	if err := os.MkdirAll(mgr.dexDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mgr.dexDir(), "dexc.db"), nil, 0o000); err != nil {
		t.Fatal(err)
	}
	var pathErr *fs.PathError
	if err := wipeWithin(t, "wipe whose check fails", mgr); !wipeErrIs(err, ErrTradingDataCheck) || errors.As(err, &pathErr) {
		t.Errorf("wipe whose check fails: %v, want %v and no removal's error in it", err, ErrTradingDataCheck)
	}
	wipeLeft(t, "wipe whose check fails", mgr.dexDir())
}

// TestWipeAfterShutdown: a wipe that meets a Shutdown already done removes
// nothing.
func TestWipeAfterShutdown(t *testing.T) {
	mgr := newWipeMgr(t)
	mgr.Shutdown()
	if err := wipeWithin(t, "wipe after Shutdown", mgr); !wipeErrIs(err, ErrShutDown) {
		t.Errorf("wipe after Shutdown: %v, want %v", err, ErrShutDown)
	}
	wipeLeft(t, "wipe after Shutdown", mgr.RootDir())
}

// TestWipeErrorsDistinct: the settings page tells the wipe's errors apart:
// a refusal shows the reset line, a failed check its error, a Shutdown that
// came first nothing, and a removal's error exits the app.
func TestWipeErrorsDistinct(t *testing.T) {
	errs := []error{ErrTradingTurningOn, ErrTradingDataExists, ErrTradingDataCheck, ErrShutDown}
	for i, a := range errs {
		for j, b := range errs {
			if i != j && errors.Is(a, b) {
				t.Errorf("wipe error %q reads as %q, want them distinct", a, b)
			}
		}
	}
}

// TestWipeRemovalFails: a removal that fails comes back as the removal's
// error, none of the check's, so Settings logs it and exits.
func TestWipeRemovalFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("neither Windows nor root keeps a file in a read-only folder")
	}
	mgr := newWipeMgr(t)
	locked := filepath.Join(mgr.RootDir(), "locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) }) // before the TempDir's removal
	err := wipeWithin(t, "wipe whose removal fails", mgr)
	for _, other := range []error{ErrTradingTurningOn, ErrTradingDataExists, ErrTradingDataCheck, ErrShutDown} {
		if errors.Is(err, other) {
			err = nil
		}
	}
	if err == nil {
		t.Error("wipe whose removal fails: no removal error, want one")
	}
	wipeLeft(t, "wipe whose removal fails", filepath.Join(locked, "f"))
}

// TestWipeRemoves: the wipe shuts the manager and its wallet down before the
// removal, which Windows refuses on open files; only Windows tells the order.
func TestWipeRemoves(t *testing.T) {
	mgr := newWipeMgr(t)
	if _, err := mgr.CreateNewDCRWallet("w", "spending pass", sharedW.PassphraseTypePass, sharedW.WordSeed33); err != nil {
		t.Fatal(err)
	}
	if err := wipeWithin(t, "wipe with no DEX data", mgr); err != nil {
		t.Errorf("wipe with no DEX data: %v", err)
	}
	if _, err := os.Stat(mgr.RootDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wipe with no DEX data left the network's folder: %v", err)
	}
	if err := mgr.params.DB.Set("wipe", "check", 1); err == nil {
		t.Error("wipe with no DEX data left the database open, want the manager shut down")
	}
	// A quit during the wipe calls Shutdown again.
	again := make(chan struct{})
	go func() { mgr.Shutdown(); close(again) }()
	select {
	case <-again:
	case <-time.After(10 * time.Second):
		t.Fatal("a second Shutdown after the wipe still blocked 10 s later, want it to return")
	}
	if !mgr.dex.turnOn.TryLock() {
		t.Fatal("a wipe left the turn-on lock held")
	}
	mgr.dex.turnOn.Unlock()
}

// TestShutdownWaitsForTurnOn: Shutdown stops core, then waits for a running
// turn-on to end before it closes the wallets and the database; a turn-on
// after it is refused before it writes.
func TestShutdownWaitsForTurnOn(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)

	mgr.dex.turnOn.Lock()
	done := make(chan struct{})
	go func() {
		mgr.Shutdown()
		close(done)
	}()
	closed := func() bool {
		mgr.dex.mu.Lock()
		defer mgr.dex.mu.Unlock()
		return mgr.dex.closed
	}
	for deadline := time.Now().Add(5 * time.Second); !closed(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			mgr.dex.turnOn.Unlock()
			t.Fatal("Shutdown did not stop the DEX client first")
		}
	}
	select {
	case <-done:
		t.Fatal("Shutdown returned during a turn-on")
	case <-time.After(200 * time.Millisecond):
	}
	if err := mgr.params.DB.Set(appConfigBucketName, "shutdown-test", true); err != nil {
		t.Errorf("database closed during a turn-on: %v", err)
	}
	if err := mgr.TurnOnTrading(w.GetWalletID(), spend, startup, nil); !errors.Is(err, ErrTradingTurningOn) {
		t.Errorf("second turn-on: %v, want %v", err, ErrTradingTurningOn)
	}
	mgr.dex.turnOn.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown still waiting after the turn-on ended")
	}
}

// TestTurnOnAfterShutdown: a turn-on that starts once Shutdown has stopped
// the DEX client is refused before it marks a trading account.
func TestTurnOnAfterShutdown(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)
	mgr.stopDEX() // Shutdown's first step
	if err := mgr.TurnOnTrading(w.GetWalletID(), spend, startup, nil); err == nil {
		t.Error("turn-on after Shutdown stopped the DEX client passed")
	}
	if acct := w.ReadInt32ConfigValueForKey(tradingAccountKey, -1); acct != -1 {
		t.Errorf("turn-on after Shutdown marked account %d as trading's", acct)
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

// TestDeleteBadTradingWallet: the wallet list's delete of a trading wallet
// that failed to load turns trading off and keeps core's data; the delete of
// another bad wallet leaves trading on.
func TestDeleteBadTradingWallet(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	var ids []int
	for _, name := range []string{"trading", "other"} {
		a, err := mgr.CreateNewDCRWallet(name, "spending pass", sharedW.PassphraseTypePass, sharedW.WordSeed33)
		if err != nil {
			t.Fatal(err)
		}
		mgr.markWalletBad(a)
		ids = append(ids, a.GetWalletID())
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, ids[0]); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(mgr.dexDir(), "dexc.db")
	if err := os.MkdirAll(mgr.dexDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(held, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := mgr.DeleteBadWallet(ids[1]); err != nil {
		t.Fatal(err)
	}
	if got := mgr.TradingWalletID(); got != ids[0] {
		t.Errorf("delete of another bad wallet: trading wallet %d, want %d", got, ids[0])
	}
	if err := mgr.DeleteBadWallet(ids[0]); err != nil {
		t.Fatal(err)
	}
	if got := mgr.TradingWalletID(); got != -1 {
		t.Errorf("delete of the bad trading wallet: trading wallet %d, want trading off", got)
	}
	if mgr.getbadWallet(ids[0]) != nil {
		t.Error("the bad trading wallet is still listed")
	}
	if _, err := os.Stat(held); err != nil {
		t.Errorf("core's data after the delete: %v, want it kept", err)
	}
	if deleted, err := mgr.TradingWalletDeleted(); !deleted || err != nil {
		t.Errorf("after the delete of the bad trading wallet: deleted %v, %v; want true", deleted, err)
	}
	// Trading on again, as after its restore and turn-on: no longer deleted.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, ids[0]); err != nil {
		t.Fatal(err)
	}
	if deleted, err := mgr.TradingWalletDeleted(); deleted || err != nil {
		t.Errorf("with trading on: deleted %v, %v; want false", deleted, err)
	}
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletKey); err != nil {
		t.Fatal(err)
	}
	// The reset deletes core's data, and with it what the delete left.
	if err := mgr.deleteTradingData(); err != nil {
		t.Fatal(err)
	}
	if deleted, err := mgr.TradingWalletDeleted(); deleted || err != nil {
		t.Errorf("after the trading data's delete: deleted %v, %v; want false", deleted, err)
	}
}

// TestTradingWalletDeletedCutShort: a turn-on cut short leaves core's data
// with trading off, and is not read as a deleted trading wallet.
func TestTradingWalletDeletedCutShort(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := os.MkdirAll(mgr.dexDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mgr.dexDir(), "dexc.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if deleted, err := mgr.TradingWalletDeleted(); deleted || err != nil {
		t.Errorf("turn-on cut short: deleted %v, %v; want false", deleted, err)
	}
}

// TestStoredBonds reads bonds not refunded from core's database as the
// refusal names them: a disabled account's alone, then beside an enabled one
// with renewal on.
func TestStoredBonds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dexc.db")
	update := func(fn func(db.DB) error) {
		t.Helper()
		d, err := bolt.NewDB(path, dex.Disabled, bolt.Opts{})
		if err != nil {
			t.Fatal(err)
		}
		defer d.(*bolt.BoltDB).Close()
		if err := fn(d); err != nil {
			t.Fatal(err)
		}
	}
	read := func(what string) *TradingResetBlockedError {
		t.Helper()
		b, err := storedBonds(path)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return b
	}
	update(func(db.DB) error { return nil })
	if b := read("no account"); b != nil {
		t.Errorf("no account: %+v, want nothing", b)
	}
	update(func(d db.DB) error {
		return d.CreateAccount(&db.AccountInfo{Host: "viewonly", DEXPubKey: dbtest.RandomAccountInfo().DEXPubKey})
	})
	if b := read("a view-only record"); b != nil {
		t.Errorf("a view-only record: %+v, want nothing", b)
	}
	// A skipped suspended account's bond, which discovery stores on the
	// view-only record: the reset check misses it until core restarts.
	update(func(d db.DB) error {
		return d.AddBond("viewonly", &db.Bond{AssetID: mon.BipID, CoinID: []byte{9}, Amount: 1e8, LockTime: 2e9, Confirmed: true})
	})
	if b := read("a view-only record's bond"); b == nil || len(b.Bonds) != 1 {
		t.Errorf("a view-only record's bond: %+v, want the bond", b)
	}
	update(func(d db.DB) error { return d.BondRefunded("viewonly", mon.BipID, []byte{9}) })
	off := dbtest.RandomAccountInfo()
	off.TargetTier = 1
	off.Bonds = []*db.Bond{{AssetID: mon.BipID, CoinID: []byte{1}, Amount: 1e8, LockTime: 2e9}}
	update(func(d db.DB) error {
		if err := d.CreateAccount(off); err != nil {
			return err
		}
		return d.ToggleAccountStatus(off.Host, true)
	})
	if b := read("a disabled account's bond"); b == nil || len(b.Bonds) != 1 || !b.Disabled || b.Renewal {
		t.Errorf("a disabled account's bond, its tier 1: %+v, want the bond, disabled, no renewal", b)
	}
	zero := dbtest.RandomAccountInfo()
	zero.TargetTier = 0
	zero.Bonds = []*db.Bond{{AssetID: mon.BipID, CoinID: []byte{2}, Amount: 1e8, LockTime: 2e9}}
	update(func(d db.DB) error { return d.CreateAccount(zero) })
	if b := read("beside an enabled account's bond"); b == nil || len(b.Bonds) != 2 || b.Disabled || b.Renewal {
		t.Errorf("beside an enabled account's bond, renewal off: %+v, want both bonds, not disabled, no renewal", b)
	}
	on := dbtest.RandomAccountInfo()
	on.TargetTier = 1
	update(func(d db.DB) error { return d.CreateAccount(on) })
	if b := read("an enabled account with renewal on"); b == nil || len(b.Bonds) != 2 || !b.Renewal {
		t.Errorf("an enabled account with renewal on and no bond: %+v, want the two bonds and renewal", b)
	}
	update(func(d db.DB) error {
		if err := d.BondRefunded(off.Host, mon.BipID, []byte{1}); err != nil {
			return err
		}
		return d.BondRefunded(zero.Host, mon.BipID, []byte{2})
	})
	if b := read("refunded bonds"); b != nil {
		t.Errorf("refunded bonds, renewal on: %+v, want nothing", b)
	}

	// Two accounts, in both orders: hosts are fixed, as core lists accounts
	// by host.
	type acct struct {
		disabled, bonded, refunded bool
		tier                       uint64
		coin                       uint32 // the bond's
	}
	pair := func(what string, a, b acct) [2]*TradingResetBlockedError {
		t.Helper()
		var got [2]*TradingResetBlockedError
		for i, order := range [2][2]acct{{a, b}, {b, a}} {
			path := filepath.Join(t.TempDir(), "dexc.db")
			d, err := bolt.NewDB(path, dex.Disabled, bolt.Opts{})
			if err != nil {
				t.Fatal(err)
			}
			for j, x := range order {
				ai := dbtest.RandomAccountInfo()
				ai.Host, ai.TargetTier, ai.Bonds = fmt.Sprintf("host%d", j), x.tier, nil
				if x.bonded {
					ai.Bonds = []*db.Bond{{AssetID: x.coin, CoinID: []byte{byte(j)}, Amount: 1e8, LockTime: 2e9}}
				}
				if err := d.CreateAccount(ai); err != nil {
					t.Fatal(err)
				}
				if x.disabled {
					if err := d.ToggleAccountStatus(ai.Host, true); err != nil {
						t.Fatal(err)
					}
				}
				if x.refunded {
					if err := d.BondRefunded(ai.Host, x.coin, []byte{byte(j)}); err != nil {
						t.Fatal(err)
					}
				}
			}
			d.(*bolt.BoltDB).Close()
			if got[i], err = storedBonds(path); err != nil || got[i] == nil {
				t.Fatalf("%s: %+v, %v", what, got[i], err)
			}
		}
		return got
	}
	disabledBond := acct{disabled: true, bonded: true, coin: mon.BipID}
	for _, b := range pair("a disabled account's bond, beside a refunded one", disabledBond, acct{bonded: true, refunded: true, coin: mon.BipID}) {
		if len(b.Bonds) != 1 || !b.Disabled {
			t.Errorf("a disabled account's bond, beside an enabled account's refunded bond: %+v, want one bond, disabled", b)
		}
	}
	for _, b := range pair("a disabled account's bond, beside renewal on", disabledBond, acct{tier: 1}) {
		if len(b.Bonds) != 1 || !b.Disabled || !b.Renewal {
			t.Errorf("a disabled account's bond, beside an enabled account with renewal on and no bond: %+v, want one bond, disabled, renewal", b)
		}
	}
	for _, b := range pair("a disabled account's bond, beside an enabled one's", disabledBond, acct{bonded: true, coin: btc.BipID}) {
		if len(b.Bonds) != 2 || b.Disabled || b.Renewal {
			t.Errorf("a disabled account's bond, beside an enabled account's: %+v, want both bonds, not disabled, no renewal", b)
		}
		if !slices.ContainsFunc(b.Bonds, func(x TradingBond) bool { return x.Symbol == "BTC" }) {
			t.Errorf("an enabled account's BTC bond: %+v, want it named BTC", b.Bonds)
		}
	}
}

// TestStartAddsViewOnly: a start with trading on and no connection to the
// VARDEX server in core tries to add the view-only one, whichever native
// wallets core holds, and passes when that fails, logging it and, only when a
// native wallet is missing, that no config was there to finish it. The VARDEX
// host is a listener that counts connections and answers none.
func TestStartAddsViewOnly(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var dials atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			conn.Close()
		}
	}()
	host := vardexHosts[utils.Simulation]
	vardexHosts[utils.Simulation] = ln.Addr().String()
	t.Cleanup(func() { vardexHosts[utils.Simulation] = host })
	var logged bytes.Buffer
	prev := log
	UseLogger(slog.NewBackend(&logged).Logger("TEST"))
	t.Cleanup(func() { UseLogger(prev) })

	for _, tc := range []struct {
		name    string
		held    []uint32
		missing bool
	}{
		{"none held", nil, true},
		{"btc held", []uint32{btc.BipID}, true},
		{"ltc held", []uint32{ltc.BipID}, true},
		{"both held", []uint32{btc.BipID, ltc.BipID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			listed := map[uint32]*dex.Asset{}
			for _, id := range tc.held {
				listed[id] = &dex.Asset{}
			}
			if err := createNativeWallets(c, appPW, listed); err != nil {
				t.Fatal(err)
			}
			if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, w.GetWalletID()); err != nil {
				t.Fatal(err)
			}
			mgr.stopCore(false)

			dials.Store(0)
			logged.Reset()
			if err := mgr.StartTrading(startup, nil); err != nil {
				t.Fatal(err)
			}
			if dials.Load() == 0 || !strings.Contains(logged.String(), "Adding the view-only connection") {
				t.Errorf("start with %v held: %d dials, log %q; want the view-only connection tried and its failure logged", tc.held, dials.Load(), logged.String())
			}
			if got := strings.Contains(logged.String(), "No VARDEX server config"); got != tc.missing {
				t.Errorf("start with %v held: the missing config logged %v, want %v", tc.held, got, tc.missing)
			}
		})
	}
}

// TestResetKeepsCoreForBonds: a refusal that lists no order keeps core
// running, logged out: here a disabled account's bond, with trading off.
func TestResetKeepsCoreForBonds(t *testing.T) {
	const startup = "startup pass"
	mon.SetHostWallet(nil, nil, 0)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(startup), nil); err != nil {
		t.Fatal(err)
	}
	// Stored before core tries the server, which is out of reach.
	info := dbtest.RandomAccountInfo()
	_ = c.AccountImport([]byte(startup), &core.Account{
		Host:      "127.0.0.1:1",
		DEXPubKey: fmt.Sprintf("%x", info.DEXPubKey.SerializeCompressed()),
		PrivKey:   fmt.Sprintf("%x", make([]byte, 31)) + "01",
	}, []*db.Bond{{AssetID: mon.BipID, CoinID: []byte{1}, Amount: 1e8, LockTime: 2e9}})
	mgr.stopCore(false)
	var blocked *TradingResetBlockedError
	if _, err := mgr.CheckTradingReset(startup); !errors.As(err, &blocked) || len(blocked.Bonds) != 1 || blocked.Booked || blocked.Match || len(blocked.NotOpened) != 0 {
		t.Fatalf("check with a disabled account's bond: %v, want it refused for that bond alone", err)
	}
	if mgr.dex.core == nil {
		t.Error("core stopped on a refusal for a bond alone, want it kept running")
	}
}

// TestResetKeepsCoreOnWait: with trading off and core's data kept, a reset
// check refused for core's BTC wallet syncing lists the wait and keeps core
// running, logged out, for the next try, with no VAR wallet: the hand-over
// another wallet's refused turn-on left is not used. A check that passes
// keeps it for the reset, and so does a check refused at login. The wait is
// forced through walletSynced: the simnet harness, when up, syncs at once.
func TestResetKeepsCoreOnWait(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	synced := false
	walletSynced = func(*core.WalletState) bool { return synced }
	t.Cleanup(func() { walletSynced = func(st *core.WalletState) bool { return st.Synced } })
	t.Cleanup(func() { mon.SetHostWallet(nil, nil, 0) }) // no closed wallet left handed over
	waiting := func(err error) bool {
		var b *TradingResetBlockedError
		return errors.As(err, &b) && b.Syncing
	}
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	newWallet := func(name string) (*dcr.Asset, uint32) {
		t.Helper()
		a, err := mgr.CreateNewDCRWallet(name, spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
		if err != nil {
			t.Fatal(err)
		}
		acct, err := tradingAccount(a.(*dcr.Asset), spend)
		if err != nil {
			t.Fatal(err)
		}
		return a.(*dcr.Asset), acct
	}
	// A turn-on cut short after core's VAR and BTC wallets: trading off.
	w, acct := newWallet("cut short")
	dcrw := w.Internal().DCR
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
	if err := createNativeWallets(c, appPW, map[uint32]*dex.Asset{btc.BipID: {}}); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	// Another wallet's turn-on, refused, left its trading account handed over.
	other, otherAcct := newWallet("other")
	otherw := other.Internal().DCR
	mon.SetHostWallet(otherw, hostSyncer{otherw}, otherAcct)

	// withDEX, which starts core for a startup passphrase change and for the
	// wipe's check, hands over no wallet with trading off either.
	if _, err := mgr.withDEX(func(c *core.Core) error {
		if err := c.Login(appPW); err != nil {
			return err
		}
		if st := c.WalletState(mon.BipID); st != nil && st.Running {
			t.Errorf("withDEX's core VAR wallet runs, on the last hand-over: %+v; want it not open", st)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mon.SetHostWallet(otherw, hostSyncer{otherw}, otherAcct) // withDEX cleared it
	mgr.dex.resetCancelEnd = time.Now().Add(time.Hour)       // an earlier check's
	if _, err := mgr.CheckTradingReset(startup); !waiting(err) {
		t.Fatalf("check with core's BTC wallet not synced: %v, want the sync wait listed", err)
	}
	if mgr.dex.resetLogout.IsZero() || !mgr.dex.resetCancelEnd.IsZero() {
		t.Errorf("check logged in with no order listed: logout %v, cancel window until %v; want a logout and no window",
			mgr.dex.resetLogout, mgr.dex.resetCancelEnd)
	}
	kept := mgr.dex.core
	if kept == nil {
		t.Fatal("core stopped on the wait line, want it kept running")
	}
	if st := kept.WalletState(mon.BipID); st != nil && st.Running {
		t.Errorf("the kept core's VAR wallet runs, on the last hand-over: %+v; want it not open", st)
	}
	if _, err := mgr.CheckTradingReset(startup); !waiting(err) {
		t.Fatalf("second check: %v, want the sync wait listed", err)
	}
	if mgr.dex.core != kept {
		t.Error("the second check started another core, want the kept one")
	}
	if _, err := mgr.CheckTradingReset("wrong startup pass"); err == nil || waiting(err) {
		t.Fatalf("check with a wrong startup passphrase: %v, want a login error", err)
	}
	if mgr.dex.core != kept {
		t.Fatal("a check refused at login stopped the kept core, want it kept")
	}
	// Waiting again, then synced: the check passes and keeps the core for
	// the reset, which then deletes the data.
	if _, err := mgr.CheckTradingReset(startup); !waiting(err) || mgr.dex.core == nil {
		t.Fatalf("check after the refusal: %v, core %v; want the sync wait with core running", err, mgr.dex.core != nil)
	}
	synced = true
	if _, err := mgr.CheckTradingReset(startup); err != nil {
		t.Fatalf("check with core's BTC wallet synced: %v", err)
	}
	if kept = mgr.dex.core; kept == nil {
		t.Fatal("the check that passed stopped core, want it kept for the reset")
	}
	if err := mgr.ResetTrading(startup); err != nil {
		t.Fatalf("reset after the check: %v", err)
	}
	if mgr.dex.core != nil {
		t.Error("core running after the reset")
	}
	if _, err := os.Stat(mgr.dexDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the reset left core's data: %v", err)
	}
}

// TestBrokenNativeWallet: a BTC wallet core holds but cannot connect, its
// database damaged, counts as one that did not open. Trading starts without
// it, and the reset names it unread and goes ahead.
func TestBrokenNativeWallet(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	// Started by hand with trading on and a BTC wallet: a start that
	// reaches the server would create an LTC wallet, and the reset's checks
	// would be refused until it synced.
	noServer(t)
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
	if err := createNativeWallets(c, appPW, map[uint32]*dex.Asset{btc.BipID: {}}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, w.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	// A turn-on that finished: its discovery returned, so no start resumes it.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingDiscoveredKey, true); err != nil {
		t.Fatal(err)
	}
	mgr.stopCore(false)
	walletDBs, _ := filepath.Glob(filepath.Join(mgr.dexDir(), "assetdb", "btc", "*", "wallet.db"))
	if len(walletDBs) != 1 {
		t.Fatalf("core's BTC wallet database: %v, want one", walletDBs)
	}
	if err := os.WriteFile(walletDBs[0], []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := mgr.StartTrading(startup, nil); err != nil {
		t.Fatalf("start with core's BTC wallet broken: %v", err)
	}
	if st := mgr.dex.core.WalletState(btc.BipID); st == nil || st.Running {
		t.Fatalf("core's broken BTC wallet: %+v, want it held and not running", st)
	}
	dust, err := mgr.CheckTradingReset(startup)
	if err != nil || len(dust) != 1 || dust[0] != (TradingCoin{Symbol: "BTC", Unread: true}) {
		t.Errorf("check with core's BTC wallet broken: %v, %v; want it unread", dust, err)
	}
	if err := mgr.ResetTrading(startup); err != nil {
		t.Errorf("reset with core's BTC wallet broken: %v", err)
	}
	if _, err := os.Stat(mgr.dexDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the reset left core's data: %v", err)
	}
}

// TestLongestEpoch: a reset check's restart waits out two of the longest
// epoch of every market on every server with an account, whichever map order
// core gives.
func TestLongestEpoch(t *testing.T) {
	if d := longestEpoch(nil); d != 0 {
		t.Fatalf("no config: got %v, want 0", d)
	}
	xcs := map[string]*core.Exchange{
		"a": {Markets: map[string]*core.Market{"m1": {EpochLen: 15_000}, "m2": {EpochLen: 60_000}, "m3": {EpochLen: 10_000}}},
		"b": {Markets: map[string]*core.Market{"m4": {EpochLen: 20_000}, "m5": {EpochLen: 5_000}}},
		"c": {Markets: map[string]*core.Market{"m6": {EpochLen: 30_000}}},
		"d": {Markets: map[string]*core.Market{"m7": {EpochLen: 90_000}}, ViewOnly: true},
	}
	// Maps iterate in random order: a pick other than the max fails within a few rounds.
	for range 50 {
		if d := longestEpoch(xcs); d != time.Minute {
			t.Fatalf("got %v, want the longest epoch, 1m0s", d)
		}
	}
}

// TestTurnOnWaitsForKeptCancel: a turn-on stopping a reset check's kept core
// first waits out the window in which that core may owe a blind cancel's
// preimage, and only while a core is kept.
func TestTurnOnWaitsForKeptCancel(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	host := vardexHosts[utils.Simulation]
	vardexHosts[utils.Simulation] = "127.0.0.1:1" // nothing listens there
	t.Cleanup(func() { vardexHosts[utils.Simulation] = host })
	var slept []time.Duration
	var mgr *AssetsManager
	shutDown := false // in the wait, as a network switch does
	realSleep := sleep
	sleep = func(d time.Duration, _ <-chan struct{}) {
		slept = append(slept, d)
		mgr.dex.mu.Lock()
		defer mgr.dex.mu.Unlock()
		if mgr.dex.core == nil {
			t.Error("turn-on waiting with the kept core stopped, want it running through the wait")
		}
		mgr.dex.closed = shutDown
	}
	t.Cleanup(func() { sleep = realSleep })
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	turnOn := func(what string, keep bool, end time.Time) {
		t.Helper()
		slept = nil
		if keep {
			if _, err := mgr.startDEX(); err != nil {
				t.Fatal(err)
			}
		}
		mgr.dex.resetCancelEnd = end
		// No core login here, with the server out of reach: the login stage
		// is the turn-on's own, sent once the kept core's wait is over.
		var stages []string
		if err := mgr.TurnOnTrading(a.GetWalletID(), spend, startup, func(p TradingProgress) { stages = append(stages, p.Stage) }); err == nil {
			t.Fatalf("%s: turn-on passed with the server out of reach", what)
		}
		var want []string
		if len(slept) == 1 && slept[0] > 0 {
			want = []string{TradingStageCancel}
		}
		if keep {
			want = append(want, TradingStageLogin)
		}
		if !slices.Equal(stages, want) {
			t.Errorf("%s: progress %v while waiting %v, want %v", what, stages, slept, want)
		}
	}
	turnOn("a core kept inside the window", true, time.Now().Add(time.Minute))
	if len(slept) != 1 || slept[0] < 30*time.Second || slept[0] > time.Minute {
		t.Errorf("a core kept inside the window: waited %v, want the minute left", slept)
	}
	turnOn("a window past the cap", true, time.Now().Add(time.Hour))
	if len(slept) != 1 || slept[0] != 2*time.Minute {
		t.Errorf("a window past the cap: waited %v, want the two-minute cap", slept)
	}
	turnOn("a core kept past the window", true, time.Now().Add(-time.Minute))
	if len(slept) > 1 || len(slept) == 1 && slept[0] > 0 {
		t.Errorf("a core kept past the window: waited %v, want no wait", slept)
	}
	turnOn("no core kept", false, time.Now().Add(time.Hour))
	if len(slept) != 0 {
		t.Errorf("no core kept: waited %v, want no wait", slept)
	}
	// A caller with no progress callback, inside the window: the wait's and
	// the login's reports both skipped.
	if _, err := mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	mgr.dex.resetCancelEnd = time.Now().Add(time.Minute)
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a core kept, no progress: turn-on panicked: %v", r)
			}
		}()
		if err := mgr.TurnOnTrading(a.GetWalletID(), spend, startup, nil); err == nil {
			t.Error("a core kept, no progress: turn-on passed with the server out of reach")
		}
	}()
	if _, err := mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	mgr.dex.resetCancelEnd = time.Now().Add(time.Minute)
	shutDown = true
	var stages []string
	if err := mgr.TurnOnTrading(a.GetWalletID(), spend, startup, func(p TradingProgress) { stages = append(stages, p.Stage) }); err == nil || !strings.Contains(err.Error(), "during the wait") {
		t.Errorf("turn-on shut down in its wait: %v, want it stopped before handing the wallet over", err)
	}
	if !slices.Equal(stages, []string{TradingStageCancel}) {
		t.Errorf("turn-on shut down in its wait: progress %v, want only the wait's", stages)
	}
}

// TestCancelWaitEndsAtShutdown: Shutdown during a turn-on's wait for a kept
// core's cancel ends the wait at once, not at the window's end.
func TestCancelWaitEndsAtShutdown(t *testing.T) {
	const spend, startup = "spending pass", "startup pass"
	host := vardexHosts[utils.Simulation]
	vardexHosts[utils.Simulation] = "127.0.0.1:1" // nothing listens there
	t.Cleanup(func() { vardexHosts[utils.Simulation] = host })
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	mgr.dex.resetCancelEnd = time.Now().Add(time.Minute)
	waiting := make(chan struct{}, 1)
	res := make(chan error, 1)
	go func() {
		res <- mgr.TurnOnTrading(a.GetWalletID(), spend, startup, func(p TradingProgress) {
			if p.Stage == TradingStageCancel {
				waiting <- struct{}{}
			}
		})
	}()
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("turn-on never reached its wait for the kept core's cancel")
	}
	mgr.stopDEX() // Shutdown's first step
	select {
	case err := <-res:
		if err == nil || !strings.Contains(err.Error(), "during the wait") {
			t.Errorf("turn-on shut down in its wait: %v, want it stopped before handing the wallet over", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("turn-on still waiting 10 s after Shutdown stopped the DEX client, want the wait ended")
	}
}
