//go:build !android && !ios

package libwallet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"decred.org/dcrdex/client/core"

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

	// No VARDEX server on testnet (nor on mainnet).
	mgr, w := newMgr(utils.Testnet)
	if err := mgr.SetStartupPassphrase(startup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	if mgr.TradingAvailable() {
		t.Error("trading available on testnet")
	}
	refused(mgr, "testnet", w.GetWalletID(), spend, startup, ErrTradingNotAvailable)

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
