package libwallet

import (
	"fmt"
	"time"

	"github.com/monetarium/monetarium-wallet/errors"
	"github.com/asdine/storm"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"

	"golang.org/x/crypto/bcrypt"
)

const (
	logFileName   = "libwallet.log"
	walletsDbName = "wallets.db"

	// Mainnet represents the main network.
	Mainnet = utils.Mainnet
	// Testnet3 represents the test network.
	Testnet = utils.Testnet

	walletsMetadataBucketName    = "metadata"
	walletStartupPassphraseField = "startup-passphrase"
	appConfigBucketName          = "app_config" // App level bucket.

	// GenesisTimestampMainnet represents the genesis timestamp for the DCR mainnet.
	GenesisTimestampMainnet = 1454954400
	// GenesisTimestampTestnet represents the genesis timestamp for the DCR testnet.
	GenesisTimestampTestnet = 1533513600

	// TargetTimePerBlockMainnet represents the target time per block in seconds for DCR mainnet.
	TargetTimePerBlockMainnet = 300
	// TargetTimePerBlockTestnet represents the target time per block in seconds for DCR testnet.
	TargetTimePerBlockTestnet = 120
)

// SaveAppConfigValue method manages all the write operations on the app's
// config.
func (mgr *AssetsManager) SaveAppConfigValue(key string, value interface{}) {
	err := mgr.params.DB.Set(appConfigBucketName, key, value)
	if err != nil {
		log.Errorf("error setting app config value for key: %s, error: %v", key, err)
	}
}

// ReadAppConfigValue reads a generic value stored against the provided key at
// the assets manager level.
func (mgr *AssetsManager) ReadAppConfigValue(key string, valueOut interface{}) {
	err := mgr.params.DB.Get(appConfigBucketName, key, valueOut)
	if err != nil && err != storm.ErrNotFound {
		log.Errorf("error reading app config value for key: %s, error: %v", key, err)
	}
}

// appConfigDelete manages all delete operations on the app's config.
func (mgr *AssetsManager) appConfigDelete(key string) {
	err := mgr.params.DB.Delete(appConfigBucketName, key)
	if err != nil {
		log.Errorf("error deleting app config value for key: %s, error: %v", key, err)
	}
}

// SetStartupPassphrase sets the startup passphrase for the wallet.
func (mgr *AssetsManager) SetStartupPassphrase(passphrase string, passphraseType int32) error {
	return mgr.ChangeStartupPassphrase("", passphrase, passphraseType)
}

// VerifyStartupPassphrase verifies the startup passphrase for the wallet.
func (mgr *AssetsManager) VerifyStartupPassphrase(startupPassphrase string) error {
	var startupPassphraseHash []byte
	err := mgr.params.DB.Get(appConfigBucketName, walletStartupPassphraseField, &startupPassphraseHash)
	if err != nil && err != storm.ErrNotFound {
		return err
	}

	if startupPassphraseHash == nil {
		// startup passphrase was not previously set
		if len(startupPassphrase) > 0 {
			return errors.E(utils.ErrInvalidPassphrase)
		}
		return nil
	}

	// startup passphrase was set, verify
	err = bcrypt.CompareHashAndPassword(startupPassphraseHash, []byte(startupPassphrase))
	if err != nil {
		return errors.E(utils.ErrInvalidPassphrase)
	}

	return nil
}

// ChangeStartupPassphrase changes the startup passphrase for the wallet. With
// trading on it is also the DEX client's password, changed first and reverted
// if Skarb then fails to store the new one.
func (mgr *AssetsManager) ChangeStartupPassphrase(oldPassphrase, newPassphrase string, passphraseType int32) error {
	if len(newPassphrase) == 0 {
		return mgr.RemoveStartupPassphrase(oldPassphrase)
	}

	err := mgr.VerifyStartupPassphrase(oldPassphrase)
	if err != nil {
		return err
	}

	startupPassphraseHash, err := bcrypt.GenerateFromPassword([]byte(newPassphrase), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	undo, unlock, err := mgr.guardStartupChange(oldPassphrase, newPassphrase, passphraseType)
	if err != nil {
		return err
	}
	defer unlock()
	var oldHash []byte
	mgr.ReadAppConfigValue(walletStartupPassphraseField, &oldHash)
	if err := mgr.params.DB.Set(appConfigBucketName, walletStartupPassphraseField, startupPassphraseHash); err != nil {
		undo()
		return err
	}
	if err := mgr.params.DB.Set(appConfigBucketName, sharedW.StartupSecurityTypeConfigKey, passphraseType); err != nil {
		// Back to the old passphrase: Skarb's hash, then the DEX's. If the
		// hash stays new, so does the DEX's password, and the new one works.
		var rerr error
		if oldHash != nil {
			rerr = mgr.params.DB.Set(appConfigBucketName, walletStartupPassphraseField, oldHash)
		} else {
			rerr = mgr.params.DB.Delete(appConfigBucketName, walletStartupPassphraseField)
		}
		if rerr == nil {
			undo()
		}
		return err
	}
	mgr.SaveAppConfigValue(sharedW.IsStartupSecuritySetConfigKey, true)
	return nil
}

// RemoveStartupPassphrase removes the startup passphrase for the wallet. It
// is refused while the DEX client uses it as its password.
func (mgr *AssetsManager) RemoveStartupPassphrase(oldPassphrase string) error {
	err := mgr.VerifyStartupPassphrase(oldPassphrase)
	if err != nil {
		return err
	}
	_, unlock, err := mgr.guardStartupChange(oldPassphrase, "", 0)
	if err != nil {
		return err
	}
	defer unlock()

	mgr.appConfigDelete(walletStartupPassphraseField)
	mgr.SaveAppConfigValue(sharedW.IsStartupSecuritySetConfigKey, false)
	mgr.appConfigDelete(sharedW.StartupSecurityTypeConfigKey)

	return nil
}

// IsStartupSecuritySet checks if the startup security is set.
func (mgr *AssetsManager) IsStartupSecuritySet() bool {
	var data bool
	mgr.ReadAppConfigValue(sharedW.IsStartupSecuritySetConfigKey, &data)
	return data
}

// IsDarkModeOn checks if the dark mode is set.
func (mgr *AssetsManager) IsDarkModeOn() bool {
	var data bool
	mgr.ReadAppConfigValue(sharedW.DarkModeConfigKey, &data)
	return data
}

// SetDarkMode sets the dark mode for the app.
func (mgr *AssetsManager) SetDarkMode(data bool) {
	mgr.SaveAppConfigValue(sharedW.DarkModeConfigKey, data)
}

// GetCurrencyConversionExchange returns the currency conversion exchange.
// FX rate sourcing was dropped in v1; this returns the persisted preference
// only and the default placeholder when none is set.
func (mgr *AssetsManager) GetCurrencyConversionExchange() string {
	var key string
	mgr.ReadAppConfigValue(sharedW.CurrencyConversionConfigKey, &key)
	if key == "" {
		return values.DefaultExchangeValue
	}
	return key
}

// SetCurrencyConversionExchange persists the currency conversion exchange
// preference. Live rate fetching is disabled in v1 — see PHASE1_STATUS.
func (mgr *AssetsManager) SetCurrencyConversionExchange(xc string) {
	mgr.rateMutex.Lock()
	defer mgr.rateMutex.Unlock()
	mgr.SaveAppConfigValue(sharedW.CurrencyConversionConfigKey, xc)
}

// ExchangeRateFetchingEnabled returns true if privacy mode isn't turned on and
// a valid exchange rate source is configured.
func (mgr *AssetsManager) ExchangeRateFetchingEnabled() bool {
	if mgr.IsPrivacyModeOn() {
		return false
	}
	xc := mgr.GetCurrencyConversionExchange()
	return xc != "" && xc != values.DefaultExchangeValue
}

// GetLanguagePreference returns the language preference.
func (mgr *AssetsManager) GetLanguagePreference() string {
	var lang string
	mgr.ReadAppConfigValue(sharedW.LanguagePreferenceKey, &lang)
	return lang
}

// SetLanguagePreference sets the language preference.
func (mgr *AssetsManager) SetLanguagePreference(lang string) {
	mgr.SaveAppConfigValue(sharedW.LanguagePreferenceKey, lang)
}

// GetUserAgent returns the user agent.
func (mgr *AssetsManager) GetUserAgent() string {
	var data string
	mgr.ReadAppConfigValue(sharedW.UserAgentConfigKey, data)
	return data
}

// SetUserAgent sets the user agent.
func (mgr *AssetsManager) SetUserAgent(data string) {
	mgr.SaveAppConfigValue(sharedW.UserAgentConfigKey, data)
}

// IsTransactionNotificationsOn checks if the transaction notifications is set.
func (mgr *AssetsManager) IsTransactionNotificationsOn() bool {
	var data bool
	mgr.ReadAppConfigValue(sharedW.TransactionNotificationConfigKey, &data)
	return data && mgr.IsPrivacyModeOn()
}

// SetTransactionsNotifications sets the transaction notifications for the app.
func (mgr *AssetsManager) SetTransactionsNotifications(data bool) {
	mgr.SaveAppConfigValue(sharedW.TransactionNotificationConfigKey, data)
}

// SetPrivacyMode sets the privacy mode for the app.
func (mgr *AssetsManager) SetPrivacyMode(isActive bool) {
	mgr.SaveAppConfigValue(sharedW.PrivacyModeConfigKey, isActive)
}

// IsPrivacyModeOn checks if the privacy mode is set.
// If Privacy mode is on, no API calls that can be made.
func (mgr *AssetsManager) IsPrivacyModeOn() bool {
	var data bool
	mgr.ReadAppConfigValue(sharedW.PrivacyModeConfigKey, &data)
	return data
}

// SetHTTPAPIPrivacyMode sets Http API the privacy mode for the app.
func (mgr *AssetsManager) SetHTTPAPIPrivacyMode(apiType utils.HTTPAPIType, isActive bool) {
	dataKey := genKey(sharedW.PrivacyModeConfigKey, apiType)
	mgr.SaveAppConfigValue(dataKey, isActive)
}

// IsHTTPAPIPrivacyModeOff returns true if the given API type is enabled and false
// if otherwise.
func (mgr *AssetsManager) IsHTTPAPIPrivacyModeOff(apiType utils.HTTPAPIType) bool {
	var data bool
	dataKey := genKey(sharedW.PrivacyModeConfigKey, apiType)
	mgr.ReadAppConfigValue(dataKey, &data)
	return data && !mgr.IsPrivacyModeOn()
}

// GetLogLevels returns the log levels.
func (mgr *AssetsManager) GetLogLevels() string {
	var logLevel string
	mgr.ReadAppConfigValue(sharedW.LogLevelConfigKey, &logLevel)
	if logLevel == "" {
		// return default debug level if no option is stored.
		return utils.DefaultLogLevel
	}
	return logLevel
}

// SetLogLevels sets the log levels.
func (mgr *AssetsManager) SetLogLevels(logLevel string) {
	mgr.SaveAppConfigValue(sharedW.LogLevelConfigKey, logLevel)
	SetLogLevels(logLevel)
}

// SetExchangeConfig sets the exchange config for the asset.
func (mgr *AssetsManager) SetExchangeConfig(data sharedW.ExchangeConfig) {
	mgr.SaveAppConfigValue(sharedW.ExchangeSourceDstnTypeConfigKey, data)
}

// GetExchangeConfig returns the previously set exchange config for the asset.
func (mgr *AssetsManager) GetExchangeConfig() *sharedW.ExchangeConfig {
	data := &sharedW.ExchangeConfig{}
	mgr.ReadAppConfigValue(sharedW.ExchangeSourceDstnTypeConfigKey, data)
	return data
}

// IsExchangeConfigSet checks if the exchange config is set for the asset.
func (mgr *AssetsManager) IsExchangeConfigSet() bool {
	return mgr.GetExchangeConfig().SourceAsset != utils.NilAsset
}

// ClearExchangeConfig clears the wallet's exchange config.
func (mgr *AssetsManager) ClearExchangeConfig() {
	mgr.appConfigDelete(sharedW.ExchangeSourceDstnTypeConfigKey)
}

// IsTotalBalanceVisible checks if the total balance visibility is set.
func (mgr *AssetsManager) IsTotalBalanceVisible() bool {
	var data bool
	mgr.ReadAppConfigValue(sharedW.HideTotalBalanceConfigKey, &data)
	return data
}

// SetTotalBalanceVisibility sets the transaction notifications for the app.
func (mgr *AssetsManager) SetTotalBalanceVisibility(data bool) {
	mgr.SaveAppConfigValue(sharedW.HideTotalBalanceConfigKey, data)
}

func genKey(prefix, identifier interface{}) string {
	return fmt.Sprintf("%v-%v", prefix, identifier)
}

// GetDBDriver returns the saved db driver.
func (mgr *AssetsManager) GetDBDriver() string {
	var dbDriver string
	mgr.ReadAppConfigValue(sharedW.DBDriverConfigKey, &dbDriver)
	if dbDriver == "" {
		// return default db driver if no option is stored.
		return BoltDB
	}
	return dbDriver
}

// SetDBDriver sets the db driver.
func (mgr *AssetsManager) SetDBDriver(dbDriver string) {
	mgr.SaveAppConfigValue(sharedW.DBDriverConfigKey, dbDriver)
}

// GetGenesisTimestamp returns the genesis timestamp for the provided asset type and network.
func (mgr *AssetsManager) GetGenesisTimestamp(assetType utils.AssetType, network utils.NetworkType) int64 {
	return dcr.GetGenesisTimestamp(network)
}

// GetTargetTimePerBlock returns the target time per block for the provided asset type and network.
func (mgr *AssetsManager) GetTargetTimePerBlock(assetType utils.AssetType, network utils.NetworkType) int64 {
	return dcr.GetTargetTimePerBlock(network)
}

// IsInternalStorageSufficient checks if the available disk space is sufficient for the
// wallet's operations.
func (mgr *AssetsManager) IsInternalStorageSufficient(assetType utils.AssetType, network utils.NetworkType) (bool, int64, uint64) {
	// Current timestamp in seconds
	currentTime := time.Now().Unix()

	// Calculate the estimated blocks since genesis
	blocksSinceGenesis := (currentTime - mgr.GetGenesisTimestamp(assetType, network)) / mgr.GetTargetTimePerBlock(assetType, network)

	// Estimated space requirement in MB (1MB per 1000 blocks)
	estimatedHeadersSize := blocksSinceGenesis / 1000

	// Get free internal memory in MB
	freeInternalMemory, err := utils.GetFreeDiskSpace()
	if err != nil {
		log.Infof("Error checking free disk space: %v", err)
		return false, 0, 0
	}

	// Check if available space is insufficient
	if uint64(estimatedHeadersSize) > freeInternalMemory {
		log.Infof("Insufficient storage space. Estimated headers size: %d MB, Free internal memory: %d MB\n", estimatedHeadersSize, freeInternalMemory)
		return false, estimatedHeadersSize, freeInternalMemory
	}

	return true, 0, 0
}
