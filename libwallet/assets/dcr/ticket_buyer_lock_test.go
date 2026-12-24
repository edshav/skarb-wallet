package dcr

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	vspd "github.com/decred/vspd/types/v3"

	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const buyerPass = "spending pass"

func newBuyerAsset(t *testing.T) *Asset { return newUnlockableAsset(t, buyerPass) }

// newUnlockableAsset makes a wallet that closes only after the buyer's runs and the
// VSP recovery each UnlockWallet starts have ended: the recovery panics on a
// closed wallet.
func newUnlockableAsset(t *testing.T, pass string) *Asset {
	t.Helper()
	asset, _ := newTestAsset(t, pass)
	t.Cleanup(func() {
		_ = asset.StopAutoTicketsPurchase() // fails when none runs
		buf := make([]byte, 1<<20)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			stacks := string(buf[:runtime.Stack(buf, true)])
			if !strings.Contains(stacks, "(*Asset).UnlockWallet") && !strings.Contains(stacks, "(*Asset).StartTicketBuyer") &&
				!strings.Contains(stacks, "(*Asset).holdUnlockWhile") {
				return
			}
		}
		t.Error("a run or a VSP recovery still going")
	})
	return asset
}

// lockedSoon reports whether the wallet is locked within a few seconds: the
// buyer's run ends after StopAutoTicketsPurchase returns.
func lockedSoon(asset *Asset) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if asset.IsLocked() {
			return true
		}
	}
	return false
}

// TestTicketBuyerLocksAgain: a wallet the ticket buyer unlocked is locked
// again once the buyer stops or fails to start.
func TestTicketBuyerLocksAgain(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		asset := newBuyerAsset(t)
		asset.SetAutoTicketsBuyerConfig("", 0, 0)
		if err := asset.StartTicketBuyer(buyerPass); err != nil {
			t.Fatal(err)
		}
		if asset.IsLocked() {
			t.Fatal("wallet locked with the buyer running")
		}
		if err := asset.StopAutoTicketsPurchase(); err != nil {
			t.Fatal(err)
		}
		if !lockedSoon(asset) {
			t.Error("wallet left unlocked after the buyer stopped")
		}
	})
	t.Run("not started", func(t *testing.T) {
		asset := newBuyerAsset(t)
		asset.SetAutoTicketsBuyerConfig("http://127.0.0.1:1", 0, 0) // refuses connections
		if err := asset.StartTicketBuyer(buyerPass); err == nil {
			t.Fatal("buyer started without its VSP")
		}
		if !asset.IsLocked() {
			t.Error("wallet left unlocked by a buyer that did not start")
		}
	})
}

// TestTicketBuyerWrongPassphrase: the buyer does not start with a wrong or
// empty passphrase, also while something else has the wallet unlocked, which it
// then leaves unlocked.
func TestTicketBuyerWrongPassphrase(t *testing.T) {
	asset := newBuyerAsset(t)
	asset.SetAutoTicketsBuyerConfig("", 0, 0)
	for _, unlocked := range []bool{false, true} {
		if unlocked {
			if err := asset.UnlockWallet(buyerPass); err != nil {
				t.Fatal(err)
			}
		}
		for _, pass := range []string{"wrong pass", ""} {
			err := asset.StartTicketBuyer(pass)
			if err == nil || err.Error() != utils.ErrInvalidPassphrase {
				t.Errorf("unlocked=%v, passphrase %q: %v, want %s", unlocked, pass, err, utils.ErrInvalidPassphrase)
			}
			if asset.IsAutoTicketsPurchaseActive() {
				t.Fatalf("unlocked=%v, passphrase %q: the buyer runs", unlocked, pass)
			}
			if asset.IsLocked() == unlocked {
				t.Errorf("unlocked=%v, passphrase %q: the refused start changed it", unlocked, pass)
			}
		}
	}
}

// blockedVSP is a VSP that answers vspinfo only once open is called. asked
// gets one value per request.
func blockedVSP(t *testing.T) (url string, asked chan struct{}, open func()) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	asked = make(chan struct{}, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		<-gate
		b, _ := json.Marshal(vspd.VspInfoResponse{APIVersions: []int64{3}, Timestamp: time.Now().Unix(),
			PubKey: pub, FeePercentage: 1, Network: "simnet"})
		w.Header().Set("VSP-Server-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(priv, b)))
		_, _ = w.Write(b)
	}))
	open = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(func() { open(); srv.Close() })
	return srv.URL, asked, open
}

func waitAsked(t *testing.T, asked chan struct{}, n int) {
	t.Helper()
	for range n {
		select {
		case <-asked:
		case <-time.After(10 * time.Second):
			t.Fatal("the VSP was not asked")
		}
	}
}

// waitHolds waits until at most n purchases and runs hold the wallet unlocked.
func waitHolds(t *testing.T, asset *Asset, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		asset.unlockHoldMu.Lock()
		got := asset.unlockHolds
		asset.unlockHoldMu.Unlock()
		if got <= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d holds, want at most %d", got, n)
		}
	}
}

// TestTicketBuyerKeepsUserUnlock: the buyer does not lock a wallet that was
// unlocked before it started, unless it had to unlock it again itself.
func TestTicketBuyerKeepsUserUnlock(t *testing.T) {
	asset := newBuyerAsset(t)
	asset.SetAutoTicketsBuyerConfig("", 0, 0)
	if err := asset.UnlockWallet(buyerPass); err != nil {
		t.Fatal(err)
	}
	run := func(during func()) {
		t.Helper()
		if err := asset.StartTicketBuyer(buyerPass); err != nil {
			t.Fatal(err)
		}
		during()
		if err := asset.StopAutoTicketsPurchase(); err != nil {
			t.Fatal(err)
		}
		waitHolds(t, asset, 0)
	}
	run(func() {})
	if asset.IsLocked() {
		t.Error("the buyer locked a wallet it had not unlocked")
	}
	run(func() {
		asset.LockWallet() // as the end of a sync does
		// Unlocks, then fails: the wallet has no network.
		if err := asset.buyTickets(t.Context(), buyerPass, 0, 0, asset.AutoTicketsBuyerConfig(), 1); err == nil {
			t.Error("tickets bought without a network")
		}
		if asset.IsLocked() {
			t.Error("the purchase did not unlock the wallet")
		}
	})
	if !asset.IsLocked() {
		t.Error("wallet left unlocked after a purchase of the buyer unlocked it")
	}
	if err := asset.UnlockWallet(buyerPass); err != nil {
		t.Fatal(err)
	}
	run(func() {})
	if asset.IsLocked() {
		t.Error("the buyer locked a wallet that only its last run had unlocked")
	}
}

// TestTicketBuyerLockedAtStart: a wallet locked while a run's start waits for
// its VSP, as a sync's end does, stays locked: the run unlocks it to buy only.
func TestTicketBuyerLockedAtStart(t *testing.T) {
	asset := newBuyerAsset(t)
	url, asked, open := blockedVSP(t)
	asset.SetAutoTicketsBuyerConfig("", 0, 0)
	asset.SaveLastUsedVSP(url)
	if err := asset.StartTicketBuyer(buyerPass); err != nil {
		t.Fatal(err)
	}
	waitAsked(t, asked, 2)
	asset.LockWallet()
	open()
	time.Sleep(time.Second) // for the run to pass its start
	if !asset.IsLocked() {
		t.Error("the run unlocked the wallet at its start")
	}
	if err := asset.StopAutoTicketsPurchase(); err != nil {
		t.Fatal(err)
	}
	waitHolds(t, asset, 0)
	if !asset.IsLocked() {
		t.Error("wallet left unlocked after the buyer stopped")
	}
}

// TestTicketBuyerRestart: a run stopped while busy, whose end comes after a new
// run's start, neither locks the wallet under the new run nor stops it.
func TestTicketBuyerRestart(t *testing.T) {
	asset := newBuyerAsset(t)
	url, asked, open := blockedVSP(t)
	asset.SetAutoTicketsBuyerConfig("", 0, 0)
	asset.SaveLastUsedVSP(url) // each run asks it first
	if err := asset.StartTicketBuyer(buyerPass); err != nil {
		t.Fatal(err)
	}
	waitAsked(t, asked, 2) // the unlock's recovery and the run's
	if err := asset.StopAutoTicketsPurchase(); err != nil {
		t.Fatal(err)
	}
	if err := asset.StartTicketBuyer(buyerPass); err != nil {
		t.Fatal(err)
	}
	open()
	waitHolds(t, asset, 1) // the old run has ended
	if asset.IsLocked() {
		t.Error("the old run's end locked the wallet under the new run")
	}
	if !asset.IsAutoTicketsPurchaseActive() {
		t.Fatal("the old run's end stopped the new run")
	}
	if err := asset.StopAutoTicketsPurchase(); err != nil {
		t.Fatal(err)
	}
	if !lockedSoon(asset) {
		t.Error("wallet left unlocked after the new run stopped")
	}
}

// TestTicketBuyerStartedTwice: of two starts at once one is refused, so that
// Stop ends the only run.
func TestTicketBuyerStartedTwice(t *testing.T) {
	asset := newBuyerAsset(t)
	url, asked, open := blockedVSP(t)
	asset.SetAutoTicketsBuyerConfig(url, 0, 0)
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- asset.StartTicketBuyer(buyerPass) }()
	}
	waitAsked(t, asked, 3) // both starts and the unlock's recovery
	open()
	if err1, err2 := <-errs, <-errs; (err1 == nil) == (err2 == nil) {
		t.Errorf("two starts at once: %v and %v, want one refused", err1, err2)
	}
	if err := asset.StopAutoTicketsPurchase(); err != nil {
		t.Fatal(err)
	}
	if !lockedSoon(asset) {
		t.Error("wallet left unlocked after the buyer stopped")
	}
}

// TestHoldUnlockWhile: work that ends leaves the wallet unlocked while a VSP
// fee is unpaid, and it is locked once the fee is paid or the limit is over.
func TestHoldUnlockWhile(t *testing.T) {
	// start unlocks the wallet for work that ends with the fee unpaid.
	start := func(t *testing.T, limit time.Duration) (*Asset, *atomic.Bool) {
		asset := newBuyerAsset(t)
		unpaid := new(atomic.Bool)
		unpaid.Store(true)
		release := asset.holdUnlock()
		if err := asset.unlockHeld(buyerPass); err != nil {
			t.Fatal(err)
		}
		asset.holdUnlockWhile(func(context.Context) bool { return unpaid.Load() }, 10*time.Millisecond, limit)
		release()
		return asset, unpaid
	}
	t.Run("paid", func(t *testing.T) {
		asset, unpaid := start(t, time.Hour)
		time.Sleep(200 * time.Millisecond)
		if asset.IsLocked() {
			t.Fatal("wallet locked with the fee unpaid")
		}
		unpaid.Store(false)
		if !lockedSoon(asset) {
			t.Error("wallet left unlocked after the fee was paid")
		}
	})
	t.Run("never paid", func(t *testing.T) {
		asset, _ := start(t, 500*time.Millisecond)
		if asset.IsLocked() {
			t.Fatal("wallet locked before the limit")
		}
		if !lockedSoon(asset) {
			t.Error("wallet left unlocked after the limit")
		}
	})
	t.Run("no answer", func(t *testing.T) {
		asset := newBuyerAsset(t)
		release := asset.holdUnlock()
		if err := asset.unlockHeld(buyerPass); err != nil {
			t.Fatal(err)
		}
		asset.holdUnlockWhile(func(ctx context.Context) bool { <-ctx.Done(); return true }, 10*time.Millisecond, 500*time.Millisecond)
		release()
		if !lockedSoon(asset) {
			t.Error("wallet left unlocked after the limit by a VSP that does not answer")
		}
	})
	t.Run("locked meanwhile", func(t *testing.T) {
		asset, unpaid := start(t, time.Hour)
		asset.LockWallet()
		if !asset.IsLocked() {
			t.Fatal("the lock waits for the fee")
		}
		if err := asset.UnlockWallet(buyerPass); err != nil { // by the user
			t.Fatal(err)
		}
		unpaid.Store(false)
		waitHolds(t, asset, 0)
		if asset.IsLocked() {
			t.Error("the fee's hold locked a wallet the user unlocked")
		}
	})
	t.Run("a lock ends it", func(t *testing.T) {
		asset, _ := start(t, time.Hour)
		asset.LockWallet()
		waitHolds(t, asset, 0)
	})
	t.Run("other work", func(t *testing.T) {
		asset, unpaid := start(t, time.Hour)
		addr, err := asset.CurrentAddress(0)
		if err != nil {
			t.Fatal(err)
		}
		for _, pass := range []string{buyerPass, "wrong pass"} {
			good := pass == buyerPass
			if _, err := asset.SignMessage(pass, addr, "text"); (err == nil) != good {
				t.Errorf("message signed with %q: %v", pass, err)
			}
			if _, err := asset.CreateNewAccount("account of "+pass, pass); (err == nil) != good {
				t.Errorf("account created with %q: %v", pass, err)
			}
			// As a send does.
			if err := asset.unlockHeldWith(asset.Wallet.UnlockWallet, pass); (err == nil) != good {
				t.Errorf("unlocked with %q: %v", pass, err)
			}
			if asset.IsLocked() {
				t.Fatalf("work with %q locked the wallet under the fee's hold", pass)
			}
		}
		unpaid.Store(false)
		if !lockedSoon(asset) {
			t.Fatal("wallet left unlocked after the fee was paid")
		}
		waitHolds(t, asset, 0)
		if _, err := asset.SignMessage(buyerPass, addr, "text"); err != nil || !asset.IsLocked() {
			t.Errorf("message signed on a locked wallet: %v, locked again: %v", err, asset.IsLocked())
		}
		if _, err := asset.CreateNewAccount("another", buyerPass); err != nil || !asset.IsLocked() {
			t.Errorf("account created on a locked wallet: %v, locked again: %v", err, asset.IsLocked())
		}
	})
	t.Run("passphrase change", func(t *testing.T) {
		asset, unpaid := start(t, time.Hour)
		if err := asset.ChangePrivatePassphraseForWallet(buyerPass, "new pass", sharedW.PassphraseTypePass); err != nil {
			t.Fatal(err)
		}
		unpaid.Store(false)
		if !lockedSoon(asset) {
			t.Error("wallet left unlocked after a passphrase change")
		}
	})
	t.Run("closed", func(t *testing.T) {
		asset, _ := start(t, time.Hour)
		done := make(chan struct{})
		go func() { asset.Shutdown(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("closing the wallet waits for the fee")
		}
		waitHolds(t, asset, 0)
	})
}

// TestUnlockHeld: work takes the right passphrase of an unlocked wallet, also
// with no stored seed to check it against, and leaves the wallet unlocked if
// the user had unlocked it.
func TestUnlockHeld(t *testing.T) {
	for _, noSeed := range []bool{false, true} {
		for _, byUser := range []bool{false, true} {
			t.Run(fmt.Sprintf("no seed=%v/unlocked by the user=%v", noSeed, byUser), func(t *testing.T) {
				asset := newBuyerAsset(t)
				if noSeed {
					asset.EncryptedMnemonic = nil
				}
				if byUser {
					if err := asset.UnlockWallet(buyerPass); err != nil {
						t.Fatal(err)
					}
				}
				release := asset.holdUnlock()
				for range 2 {
					if err := asset.unlockHeld(buyerPass); err != nil {
						t.Fatalf("right passphrase refused: %v", err)
					}
				}
				release()
				if got := !asset.IsLocked(); got != byUser {
					t.Errorf("wallet unlocked after the work: %v, want %v", got, byUser)
				}
			})
		}
	}
}

func TestVSPHasFee(t *testing.T) {
	paid := chainhash.Hash{1}
	for _, tc := range []struct {
		status string
		job    chainhash.Hash
		want   bool
	}{
		{"none", paid, false},
		{"received", paid, true},
		{"broadcast", paid, true},
		{"confirmed", paid, true},
		{"error", paid, true},
		{"error", chainhash.Hash{}, false}, // refused at payfee
		{"", paid, false},
	} {
		if got := vspHasFee(tc.status, paid.String(), tc.job); got != tc.want {
			t.Errorf("status %q, job's fee tx %v: got %v, want %v", tc.status, tc.job, got, tc.want)
		}
	}
}

// TestSyncEndsDuringHold: a sync canceled while a VSP fee keeps the wallet
// unlocked, or while other work unlocks it, ends soon and leaves it locked.
func TestSyncEndsDuringHold(t *testing.T) {
	// cancel cancels a running sync that ends as SpvSync's does.
	cancel := func(t *testing.T, asset *Asset) {
		t.Helper()
		syncRunning(asset)
		asset.syncData.mu.Lock()
		asset.syncData.cancelSync = sync.OnceFunc(func() { go asset.resetSyncData() })
		asset.syncData.mu.Unlock()
		waitClosed(t, cancelSync(asset), "CancelSync")
	}
	t.Run("fee unpaid", func(t *testing.T) {
		asset := newBuyerAsset(t)
		release := asset.holdUnlock()
		if err := asset.unlockHeld(buyerPass); err != nil {
			t.Fatal(err)
		}
		asset.holdUnlockWhile(func(context.Context) bool { return true }, 10*time.Millisecond, time.Hour)
		release()
		if asset.IsLocked() {
			t.Fatal("wallet locked with the fee unpaid")
		}
		cancel(t, asset)
		if !asset.IsLocked() {
			t.Error("wallet left unlocked after the sync ended")
		}
		waitHolds(t, asset, 0)
	})
	t.Run("unlocks in progress", func(t *testing.T) {
		asset := newBuyerAsset(t)
		var work sync.WaitGroup
		for range 4 {
			work.Go(func() {
				for range 5 {
					release := asset.holdUnlock()
					if err := asset.unlockHeld(buyerPass); err != nil {
						t.Error(err)
					}
					release()
				}
			})
		}
		for range 3 {
			cancel(t, asset)
		}
		work.Wait()
		if !asset.IsLocked() {
			t.Error("wallet left unlocked after the work ended")
		}
	})
}
