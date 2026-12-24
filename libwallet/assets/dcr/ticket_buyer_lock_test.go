package dcr

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	vspd "github.com/decred/vspd/types/v3"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const buyerPass = "spending pass"

// newBuyerAsset makes a wallet that closes only after the buyer's runs and the
// VSP recovery each UnlockWallet starts have ended: the recovery panics on a
// closed wallet.
func newBuyerAsset(t *testing.T) *Asset {
	t.Helper()
	asset, _ := newTestAsset(t, buyerPass)
	t.Cleanup(func() {
		_ = asset.StopAutoTicketsPurchase() // fails when none runs
		buf := make([]byte, 1<<20)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			stacks := string(buf[:runtime.Stack(buf, true)])
			if !strings.Contains(stacks, "(*Asset).UnlockWallet") && !strings.Contains(stacks, "(*Asset).StartTicketBuyer") {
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

// TestUnlockHeld: work takes the right passphrase of an unlocked wallet, with
// spaces around it or with no stored seed to check it against, and leaves the
// wallet unlocked if the user had unlocked it.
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
					if err := asset.unlockHeld(" " + buyerPass + " "); err != nil {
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
