package libwallet

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"decred.org/dcrdex/client/mnemonic"
	"github.com/monetarium/monetarium-wallet/errors"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// dexAppSeedKey keys the DEX app seed's derivation. The native BTC and LTC
// wallets and every bond take their keys from that seed, so another key would
// restore none of them from the trading wallet's seed. It may never change.
const dexAppSeedKey = "Skarb DEX app seed v1"

// dexAppSeedBirthday is the day the BTC and LTC wallets rescan from after a
// restore. No Skarb release offered trading before it. It may never move
// later: the rescan would miss funds received before the new date.
var dexAppSeedBirthday = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// DEXAppSeed returns the DEX app seed of a wallet: a 15-word DEX mnemonic
// whose entropy is the first 18 bytes of HMAC-SHA256, keyed with
// dexAppSeedKey, of the wallet's seed bytes, read from the mnemonic the
// wallet stores. A wallet with no stored mnemonic has none.
func (mgr *AssetsManager) DEXAppSeed(walletID int, privPass string) (string, error) {
	w := mgr.WalletWithID(walletID)
	if w == nil {
		return "", errors.New(utils.ErrNotExist)
	}
	words, err := w.DecryptSeed(privPass)
	if err != nil {
		return "", err
	}
	seedType, err := mgr.storedSeedType(w, words)
	if err != nil {
		return "", err
	}
	seed, err := sharedW.DecodeSeedMnemonic(words, utils.DCRWalletAsset, seedType)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(dexAppSeedKey))
	mac.Write(seed)
	for i := range seed {
		seed[i] = 0
	}
	return mnemonic.GenerateMnemonic(mac.Sum(nil)[:18], dexAppSeedBirthday)
}

// storedSeedType reads the seed type of a stored mnemonic from its word count.
// A hex seed, which an older Skarb stored for a hex restore, carries none: its
// type is the one whose default account xpub matches the wallet's own.
func (mgr *AssetsManager) storedSeedType(w sharedW.Asset, words string) (sharedW.WordSeedType, error) {
	switch n := len(strings.Fields(words)); n {
	case 12, 24, 33:
		return sharedW.WordSeedType(n), nil
	case 1:
	default:
		return 0, fmt.Errorf("stored seed has %d words", n)
	}

	matcher, ok := w.(interface {
		AccountXPubMatches(account uint32, legacyXPub, slip044XPub string) (bool, error)
	})
	if !ok {
		return 0, fmt.Errorf("wallet %d cannot match xpubs", w.GetWalletID())
	}
	// 12 and 24 words decode a hex alike, so the choice is BIP39 or PGP.
	var found []sharedW.WordSeedType
	for _, t := range []sharedW.WordSeedType{sharedW.WordSeed12, sharedW.WordSeed33} {
		legacy, slip044, err := deriveBIP44AccountXPubsForDCR(words, t, dcr.DefaultAccountNum, mgr.chainsParams.DCR)
		if err != nil {
			continue // not a seed of this type
		}
		match, err := matcher.AccountXPubMatches(dcr.DefaultAccountNum, legacy, slip044)
		if err != nil {
			return 0, err
		}
		if match {
			found = append(found, t)
		}
	}
	if len(found) != 1 {
		return 0, fmt.Errorf("stored hex seed matches %d seed types", len(found))
	}
	return found[0], nil
}
