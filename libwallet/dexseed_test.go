package libwallet

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestDEXAppSeedVector pins the DEX app seed each trading-wallet seed gives.
// A restore from the trading wallet's seed finds the BTC and LTC funds and the
// bonds only if every Skarb version derives the same DEX app seed, so these
// values never change. They were computed outside this code: the seed bytes
// and the HMAC with Python's hashlib and hmac, the 15 words with DCRDEX's
// mnemonic.GenerateMnemonic at the 2026-12-01 birthday.
func TestDEXAppSeedVector(t *testing.T) {
	const pass = "dex seed vector"
	vectors := []struct {
		seedType sharedW.WordSeedType
		hex      string
		words    string
		dexSeed  string
	}{{
		seedType: sharedW.WordSeed12,
		hex:      "000102030405060708090a0b0c0d0e0f",
		words:    "abandon amount liar amount expire adjust cage candy arch gather drum buyer",
		dexSeed:  "mom museum fork alert salute sweet amateur drift wedding gorilla slide version team chuckle special",
	}, {
		seedType: sharedW.WordSeed24,
		hex:      "101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f",
		words:    "avoid mass luggage choice fabric argue gather cash brand thought elegant dinner acoustic much milk lucky change deer apart february ready bird reward van",
		dexSeed:  "crop session wood wrap habit field force frequent horn grass spider shuffle zone possible spatial",
	}, {
		seedType: sharedW.WordSeed33,
		hex:      "303132333435363738393a3b3c3d3e3f404142434445464748494a4b4c4d4e4f",
		words:    "chairlift company checkup concurrent choking conformist Christmas consensus classic corporate cleanup councilman cobra crucifix concert customer crackdown decadence crowfoot decimal crumpled detector cubic determine deadbolt dinosaur dogsled disable drainage disruptive drifter document quiver",
		dexSeed:  "shoulder net setup flame budget borrow cash crucial brass stuff trend build evoke possible square",
	}}

	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)

	for _, v := range vectors {
		n := strconv.Itoa(v.seedType.ToInt())
		check := func(w sharedW.Asset, how, wantStored string) {
			t.Helper()
			got, err := mgr.DEXAppSeed(w.GetWalletID(), pass)
			if err != nil || got != v.dexSeed {
				t.Errorf("%s words, %s: DEX app seed %q (%v), want %q", n, how, got, err, v.dexSeed)
			}
			stored, err := w.DecryptSeed(pass)
			if err != nil || stored != wantStored {
				t.Errorf("%s words, %s: stores %q (%v), want %q", n, how, stored, err, wantStored)
			}
		}

		w, err := mgr.RestoreDCRWallet(n+" words", v.words, pass, v.seedType, sharedW.PassphraseTypePass)
		if err != nil {
			t.Fatal(err)
		}
		check(w, "restored from words", v.words)

		w, err = mgr.RestoreDCRWallet(n+" hex", v.hex, pass, v.seedType, sharedW.PassphraseTypePass)
		if err != nil {
			t.Fatal(err)
		}
		check(w, "restored from hex", v.words)

		// A wallet an older Skarb restored from hex stores the hex, with no
		// seed type: DEXAppSeed finds the type by the xpub match.
		w, err = dcr.RestoreWallet(v.hex, &sharedW.AuthInfo{
			Name:            n + " stored hex",
			PrivatePass:     pass,
			PrivatePassType: sharedW.PassphraseTypePass,
			WordSeedType:    v.seedType,
		}, mgr.params)
		if err != nil {
			t.Fatal(err)
		}
		mgr.addWallet(w)
		check(w, "storing hex", v.hex)

		// The same, on the legacy coin type that earlier versions used by default.
		w, err = dcr.RestoreWallet(v.hex, &sharedW.AuthInfo{
			Name:                n + " stored hex legacy",
			PrivatePass:         pass,
			PrivatePassType:     sharedW.PassphraseTypePass,
			WordSeedType:        v.seedType,
			UseLegacyHDCoinType: true,
		}, mgr.params)
		if err != nil {
			t.Fatal(err)
		}
		mgr.addWallet(w)
		check(w, "storing hex, legacy coin type", v.hex)
	}

	// A hex the chosen type has no words for keeps the hex: 16 bytes would be
	// 17 PGP words, which no word count names. The seed is those 16 bytes.
	const hex16 = "000102030405060708090a0b0c0d0e0f"
	w, err := mgr.RestoreDCRWallet("33 words, 16-byte hex", hex16, pass, sharedW.WordSeed33, sharedW.PassphraseTypePass)
	if err != nil {
		t.Fatal(err)
	}
	const want = "clump normal acid ancient uphold purpose decorate venture walnut canal render slogan void possible south"
	if got, err := mgr.DEXAppSeed(w.GetWalletID(), pass); err != nil || got != want {
		t.Errorf("33 words, 16-byte hex: DEX app seed %q (%v), want %q", got, err, want)
	}
	if stored, err := w.DecryptSeed(pass); err != nil || stored != hex16 {
		t.Errorf("33 words, 16-byte hex: stores %q (%v), want the hex", stored, err)
	}
}
