package dcr

import (
	"testing"

	bolt "go.etcd.io/bbolt"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
)

// TestPassphraseSpaces: a passphrase opens its wallet exactly as it was set, a
// space at either end included, and a stray space is refused.
func TestPassphraseSpaces(t *testing.T) {
	for _, pass := range []string{"pass", " pass", "pass "} {
		asset := newUnlockableAsset(t, pass)
		for _, typed := range []string{"pass", " pass", "pass "} {
			good := typed == pass
			if err := asset.UnlockWallet(typed); (err == nil) != good {
				t.Errorf("passphrase %q, unlock with %q: %v", pass, typed, err)
			}
			asset.LockWallet()

			release := asset.holdUnlock()
			if err := asset.unlockHeld(typed); (err == nil) != good {
				t.Errorf("passphrase %q, work on the locked wallet with %q: %v", pass, typed, err)
			}
			if err := asset.unlockHeldWith(asset.Wallet.UnlockWallet, pass); err != nil {
				t.Fatal(err)
			}
			if err := asset.unlockHeld(typed); (err == nil) != good {
				t.Errorf("passphrase %q, work on the unlocked wallet with %q: %v", pass, typed, err)
			}
			release()
		}
	}
}

// TestPassphraseChangeUndo checks a spending passphrase change whose save
// fails: the wallet goes back to the old passphrase, and so do the seed and
// the passphrase type in memory, so the seed check and a later change work
// with the old passphrase and a later save stores a seed it opens.
func TestPassphraseChangeUndo(t *testing.T) {
	const pass, pass2, pass3 = "old pass", "new pass", "third pass"
	asset, db := newTestAsset(t, pass)
	seed, err := asset.DecryptSeed(pass)
	if err != nil {
		t.Fatal(err)
	}

	// The wallets database closed under the change makes its save fail.
	path := db.Bolt.Path()
	if err := db.Bolt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := asset.ChangePrivatePassphraseForWallet(pass, pass2, sharedW.PassphraseTypePin); err == nil {
		t.Fatal("change accepted with its save failing")
	}
	b, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	db.Bolt = b

	if got := asset.PrivatePassphraseType; got != sharedW.PassphraseTypePass {
		t.Errorf("passphrase type after the undo: %d, want %d", got, sharedW.PassphraseTypePass)
	}
	if ok, err := asset.VerifySeedForWallet(seed, pass); !ok || err != nil {
		t.Errorf("seed check with the old passphrase after the undo: %v, %v", ok, err)
	}
	if err := asset.ChangePrivatePassphraseForWallet(pass, pass3, sharedW.PassphraseTypePin); err != nil {
		t.Fatalf("second change: %v", err)
	}
	var stored sharedW.Wallet
	if err := db.One("ID", asset.ID, &stored); err != nil {
		t.Fatal(err)
	}
	if _, err := stored.DecryptSeed(pass3); err != nil {
		t.Errorf("stored seed under the second change's passphrase: %v", err)
	}
	if stored.PrivatePassphraseType != sharedW.PassphraseTypePin {
		t.Errorf("stored passphrase type after the second change: %d, want %d", stored.PrivatePassphraseType, sharedW.PassphraseTypePin)
	}
}
