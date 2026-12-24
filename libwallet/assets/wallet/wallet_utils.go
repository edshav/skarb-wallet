package wallet

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/walletseed"
	"github.com/asdine/storm"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	dcrhdkeychain "github.com/monetarium/monetarium-node/hdkeychain"
	"github.com/kevinburke/nacl"
	"github.com/kevinburke/nacl/secretbox"
	"github.com/tyler-smith/go-bip39"
	"golang.org/x/crypto/scrypt"
)

const (
	// Users cannot set a wallet with this prefix.
	reservedWalletPrefix = "wallet-"

	defaultDCRRequiredConfirmations = 2

	//  - 6 confirmation is the standard for most transactions to be considered
	// secure, enough for large payments between $10,000 - $1,000,000.
	defaultBTCRequiredConfirmations = 6

	defaultLTCRequiredConfirmations = 6

	// UnminedTxHeight defines the block height of the txs in the mempool
	UnminedTxHeight int32 = -1

	// btcLogFilename defines the btc log file name
	btcLogFilename = "btc.log"

	// monLogFilename is the chain/SPV log file (was dcr.log under the Decred
	// fork). Kept as mon.log so Wallet log viewers match Monetarium branding.
	monLogFilename = "mon.log"

	// ltcLogFilename defines the ltc log file name
	ltcLogFilename = "ltc.log"
)

// InvalidBlock defines invalid height and timestamp returned in case of an error.
var InvalidBlock = &BlockInfo{
	Height:    -1, // No block has this height.
	Timestamp: -1, // Evaluates to 1969-12-31 11:59:59 +0000
}

// RequiredConfirmations specifies the minimum number of confirmations
// a transaction needs to be consider as confirmed.
func (wallet *Wallet) RequiredConfirmations() int32 {
	var spendUnconfirmed bool
	_ = wallet.ReadUserConfigValue(SpendUnconfirmedConfigKey, &spendUnconfirmed)
	if spendUnconfirmed {
		return 0
	}

	switch wallet.Type {
	case utils.BTCWalletAsset:
		return defaultBTCRequiredConfirmations
	case utils.DCRWalletAsset:
		return defaultDCRRequiredConfirmations
	case utils.LTCWalletAsset:
		return defaultLTCRequiredConfirmations
	}
	return -1 // Not supposed to happen
}

// ShutdownContextWithCancel returns a context that Shutdown cancels. One asked
// for after that is canceled already. Until its cancel is called, the context
// is kept for the wallet's lifetime.
func (wallet *Wallet) ShutdownContextWithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(wallet.life)
}

func (wallet *Wallet) MarkWalletAsDiscoveredAccounts() error {
	if wallet == nil {
		return errors.New(utils.ErrNotExist)
	}

	log.Infof("Set discovered accounts = true for wallet %d", wallet.ID)
	wallet.HasDiscoveredAccounts = true
	err := wallet.db.Save(wallet)
	if err != nil {
		return err
	}

	return nil
}

func (wallet *Wallet) batchDbTransaction(dbOp func(node storm.Node) error) (err error) {
	dbTx, err := wallet.db.Begin(true)
	if err != nil {
		return err
	}

	// Commit or rollback the transaction after f returns or panics.  Do not
	// recover from the panic to keep the original stack trace intact.
	panicked := true
	defer func() {
		if panicked || err != nil {
			_ = dbTx.Rollback()
			return
		}

		err = dbTx.Commit()
	}()

	err = dbOp(dbTx)
	panicked = false
	return err
}

// DecryptSeed decrypts wallet.EncryptedMnemonic using privatePassphrase
func (wallet *Wallet) DecryptSeed(privatePassphrase string) (string, error) {
	if wallet.EncryptedMnemonic == nil {
		return "", errors.New(utils.ErrNoSeed)
	}

	return decryptWalletMnemonic([]byte(privatePassphrase), wallet.EncryptedMnemonic)
}

// CheckPassphrase returns an error if privatePassphrase does not open the
// stored seed. It leaves no plain copy of the seed in memory.
func (wallet *Wallet) CheckPassphrase(privatePassphrase string) error {
	wallet.mu.RLock()
	encryptedMnemonic := wallet.EncryptedMnemonic
	wallet.mu.RUnlock()
	seed, err := openWalletMnemonic([]byte(privatePassphrase), encryptedMnemonic)
	clear(seed)
	return err
}

// VerifySeedForWallet compares seedMnemonic with the decrypted
// wallet.EncryptedMnemonic.
func (wallet *Wallet) VerifySeedForWallet(seedMnemonic, privpass string) (bool, error) {
	wallet.mu.RLock()
	defer wallet.mu.RUnlock()

	decryptedMnemonic, err := decryptWalletMnemonic([]byte(privpass), wallet.EncryptedMnemonic)
	if err != nil {
		return false, err
	}

	if decryptedMnemonic == seedMnemonic {
		if wallet.IsBackedUp {
			return true, nil // return early
		}

		wallet.IsBackedUp = true
		return true, utils.TranslateError(wallet.db.Save(wallet))
	}

	return false, errors.New(utils.ErrInvalid)
}

// naclLoadFromPass derives a nacl.Key from pass using scrypt.Key.
func naclLoadFromPass(pass []byte) (nacl.Key, error) {
	const N, r, p = 1 << 15, 8, 1

	hash, err := scrypt.Key(pass, nil, N, r, p, 32)
	if err != nil {
		return nil, err
	}
	return nacl.Load(utils.EncodeHex(hash))
}

// encryptWalletMnemonic encrypts the mnemonic with secretbox.EasySeal using pass.
func encryptWalletMnemonic(pass []byte, mnemonic string) ([]byte, error) {
	key, err := naclLoadFromPass(pass)
	if err != nil {
		return nil, err
	}
	return secretbox.EasySeal([]byte(mnemonic), key), nil
}

// decryptWalletMnemonic decrypts the encryptedMnemonic with secretbox.EasyOpen using pass.
func decryptWalletMnemonic(pass []byte, encryptedMnemonic []byte) (string, error) {
	mnemonic, err := openWalletMnemonic(pass, encryptedMnemonic)
	return string(mnemonic), err
}

// openWalletMnemonic is decryptWalletMnemonic for a caller that clears the
// mnemonic.
func openWalletMnemonic(pass []byte, encryptedMnemonic []byte) ([]byte, error) {
	key, err := naclLoadFromPass(pass)
	if err != nil {
		return nil, err
	}

	mnemonic, err := secretbox.EasyOpen(encryptedMnemonic, key)
	if err != nil {
		return nil, errors.New(utils.ErrInvalidPassphrase)
	}

	return mnemonic, nil
}

// For use with gomobile bind,
// doesn't support the alternative `GenerateSeed` function because it returns more than 2 types.
func generateMnemonic(wordSeedType WordSeedType) (v string, err error) {
	var entropy []byte
	// 33-word seeds and 24-word seeds both use length 32 (256 bits) while 12-word seed uses length 16 (128 bits).
	var length uint8 = dcrhdkeychain.RecommendedSeedLen
	if wordSeedType == WordSeed12 {
		length = dcrhdkeychain.MinSeedBytes
	}

	// The same HD key generation function is used for all assets,
	// because the HD key chain for each asset has the same
	// underlying structure (BTC, LTC & DCR).
	entropy, err = dcrhdkeychain.GenerateSeed(length)
	if err != nil {
		return "", err
	}

	if len(entropy) > 0 {
		return entropyWords(entropy, wordSeedType)
	}

	return "", fmt.Errorf("entropy is empty")
}

func VerifyMnemonic(seedMnemonic string, assetType utils.AssetType, seedType WordSeedType) bool {
	_, err := DecodeSeedMnemonic(seedMnemonic, assetType, seedType)
	return err == nil
}

func DecodeSeedMnemonic(seedMnemonic string, assetType utils.AssetType, seedType WordSeedType) (hashedSeed []byte, err error) {
	seedMnemonic = strings.TrimSpace(seedMnemonic)
	switch assetType {
	case utils.BTCWalletAsset, utils.DCRWalletAsset, utils.LTCWalletAsset:
		words := strings.Split(strings.TrimSpace(seedMnemonic), " ")
		var entropy []byte
		// seedMnemonic is hex string
		if len(words) == 1 {
			entropy, err = hex.DecodeString(words[0])
			if seedType == WordSeed33 {
				return entropy, err
			}
			seedMnemonic, err = bip39.NewMnemonic(entropy)
			if err != nil {
				return nil, err
			}
		}
		// seedMnemonic is list of words
		if seedType == WordSeed33 {
			hashedSeed, err = walletseed.DecodeUserInput(seedMnemonic)
		} else {
			hashedSeed, err = bip39.NewSeedWithErrorChecking(seedMnemonic, "")
		}
	default:
		err = fmt.Errorf("%v: (%v)", utils.ErrAssetUnknown, assetType)
	}
	return
}

// HexSeedWords returns a hex seed as words of the seed type chosen at its
// restore, which decode to the same seed as the hex (DecodeSeedMnemonic). It
// refuses a hex whose words would not number 33 for the PGP word list, or 12
// or 24 for BIP39, since a stored seed's type is read from its word count.
func HexSeedWords(hexSeed string, seedType WordSeedType) (string, error) {
	entropy, err := hex.DecodeString(hexSeed)
	if err != nil {
		return "", err
	}
	words, err := entropyWords(entropy, seedType)
	if err != nil {
		return "", err
	}
	n := len(strings.Fields(words))
	if (seedType == WordSeed33 && n != 33) || (seedType != WordSeed33 && n != 12 && n != 24) {
		return "", fmt.Errorf("a %d-byte hex has no words of %d-word seed type", len(entropy), seedType)
	}
	return words, nil
}

// entropyWords encodes seed entropy as words: the PGP word list for 33-word
// seeds, else BIP39.
func entropyWords(entropy []byte, seedType WordSeedType) (string, error) {
	if seedType == WordSeed33 {
		return walletseed.EncodeMnemonic(entropy), nil
	}
	return bip39.NewMnemonic(entropy)
}

func fileExists(filePath string) (bool, error) {
	_, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func moveFile(sourcePath, destinationPath string) error {
	if exists, _ := fileExists(sourcePath); exists {
		return os.Rename(sourcePath, destinationPath)
	}
	return nil
}

func backupFile(fileName string, suffix int) (newName string, err error) {
	newName = fileName + ".bak" + strconv.Itoa(suffix)
	exists, err := fileExists(newName)
	if err != nil {
		return "", err
	} else if exists {
		return backupFile(fileName, suffix+1)
	}

	err = moveFile(fileName, newName)
	if err != nil {
		return "", err
	}

	return newName, nil
}

// Balances returns the spendable balance and total balance of the wallet.
func Balances(w Asset) (AssetAmount, AssetAmount, error) {
	accountsResult, err := w.GetAccountsRaw()
	if err != nil {
		return w.ToAmount(0), w.ToAmount(0), err
	}

	var totalSpendable, totalBalance int64
	for _, account := range accountsResult.Accounts {
		totalSpendable += account.Balance.Spendable.ToInt()
		totalBalance += account.Balance.Total.ToInt()
	}

	return w.ToAmount(totalSpendable), w.ToAmount(totalBalance), nil
}

// SortTxs is a shared function that sorts the provided txs slice in ascending
// or descending order depending on newestFirst.
func SortTxs(txs []*Transaction, newestFirst bool) {
	sort.SliceStable(txs, func(i, j int) bool {
		if newestFirst {
			return txs[i].Timestamp > txs[j].Timestamp
		}
		return txs[i].Timestamp < txs[j].Timestamp
	})
}

// ParseWalletPeers is a convenience function that converts the provided
// peerAddresses string to an array of valid peer addresses.
func ParseWalletPeers(peerAddresses string, port string) ([]string, []error) {
	var persistentPeers []string
	var errs []error
	if peerAddresses != "" {
		addresses := strings.Split(peerAddresses, ";")
		for _, address := range addresses {
			host, p, err := net.SplitHostPort(address)
			// If err assume because port was not supplied.
			if err != nil {
				host = address
				p = port
			}
			peerAddress, err := utils.NormalizeAddress(host, p)
			if err != nil {
				errs = append(errs, fmt.Errorf("SPV peer address(%s) is invalid: %v", peerAddress, err))
			} else {
				persistentPeers = append(persistentPeers, peerAddress)
			}
		}
	}

	return persistentPeers, errs
}
