//go:build !android && !ios

package libwallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/server/account"
	"github.com/asdine/storm"
	"github.com/decred/slog"
	"github.com/monetarium/monetarium-node/cointype"
	werrors "github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/wallet"
	"github.com/monetarium/monetarium-wallet/wallet/udb"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// vardexHosts is the VARDEX server of each network. Core takes its TLS
// certificate from its CertStore. A network with none has no trading.
var vardexHosts = map[utils.NetworkType]string{
	utils.Testnet:    "vardex.testnet.monetarium.online:7232",
	utils.Simulation: "127.0.0.1:17273", // monetarium-dex's simnet harness
}

var dexNets = map[utils.NetworkType]dex.Network{
	utils.Mainnet:    dex.Mainnet,
	utils.Testnet:    dex.Testnet,
	utils.Simulation: dex.Simnet,
}

const (
	// tradingWalletKey, in the app config of each network, holds the trading
	// wallet's ID from the moment core has its VAR wallet: trading is on.
	tradingWalletKey = "dex_trading_wallet"
	// tradingAccountKey, in a wallet's own config, holds its trading account.
	// A reset of the trading data leaves it: the account cannot be deleted.
	tradingAccountKey  = "dex_trading_account"
	tradingAccountName = "Trading"
	// tradingWalletDeletedKey, in the app config, is set when the trading
	// wallet was deleted after it failed to load, core's data kept for the
	// wallet's restore; the trading data's delete clears it.
	tradingWalletDeletedKey = "dex_trading_wallet_deleted"
	// tradingDiscoveredKey, in the app config, is set once the VARDEX
	// account's discovery has returned for core's data; the trading data's
	// delete clears it. A start with trading on and it unset finishes a
	// turn-on cut short before discovery returned.
	tradingDiscoveredKey = "dex_trading_discovered"
	// tradingAccountXpubKey, in the app config, holds a keptAccount from the
	// moment trading is on; the trading data's delete clears it. A wallet
	// restored from the same seed takes the account by it, as core's data
	// kept through the wallet's delete uses that account's keys.
	tradingAccountXpubKey = "dex_trading_account_xpub"
)

// TradingWalletDeleted is whether the trading wallet was deleted after it
// failed to load, with core's data kept for its restore from its seed: not
// a turn-on cut short. It takes no lock, so a turn-on running does not hold
// it up.
func (mgr *AssetsManager) TradingWalletDeleted() (bool, error) {
	var deleted bool
	err := mgr.params.DB.Get(appConfigBucketName, tradingWalletDeletedKey, &deleted)
	if errors.Is(err, storm.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the trading wallet's delete: %w", err)
	}
	_, on, err := mgr.tradingWallet()
	return deleted && !on, err
}

// nativeWallets are the coins the DEX trades through DCRDEX's native SPV
// wallets, created at turn-on for each one the VARDEX server lists.
var nativeWallets = []uint32{btc.BipID, ltc.BipID}

// maxCancelWait caps a turn-on's wait for a core's cancel.
const maxCancelWait = 2 * time.Minute

// cancelWait waits d, at most maxCancelWait, for a cancel core's login sent:
// only a running core answers the server's request for its preimage. The
// core stopping, as Shutdown stops it, ends the wait: quit is its done.
func cancelWait(d time.Duration, progress func(TradingProgress), quit <-chan struct{}) {
	if d <= 0 {
		return
	}
	if d > maxCancelWait {
		log.Warnf("Core may owe a cancel's preimage for %v more; waiting %v before stopping it", d, maxCancelWait)
	}
	progress(TradingProgress{Stage: TradingStageCancel})
	sleep(min(d, maxCancelWait), quit)
}

// dexState is the DEX client of the manager's network: none until trading is
// turned on, or at start with trading on.
type dexState struct {
	turnOn sync.Mutex // held through a turn-on
	// resetLogout: when a reset check with trading off last logged the core it
	// kept out. Held under turnOn.
	resetLogout time.Time
	// resetCancelEnd: until when that core may still owe the server a blind
	// cancel's preimage, when its check listed an order; zero otherwise.
	// Held under turnOn.
	resetCancelEnd time.Time

	mu     sync.Mutex
	core   *core.Core
	stop   context.CancelFunc
	done   chan struct{}
	closed bool // by Shutdown: no core starts after it
}

func (mgr *AssetsManager) dexDir() string { return filepath.Join(mgr.RootDir(), "dex") }

// TradingAvailable is whether the network has a VARDEX server.
func (mgr *AssetsManager) TradingAvailable() bool { return vardexHosts[mgr.NetType()] != "" }

// TradingWalletID is the trading wallet's ID, or -1 with trading off.
func (mgr *AssetsManager) TradingWalletID() int {
	id, _, _ := mgr.tradingWallet()
	return id
}

// TurnOnTrading turns trading on with a wallet: it gives the wallet a trading
// account whose own passphrase is the spending passphrase, initializes the
// DEX client with the wallet's DEX app seed and the startup passphrase as its
// password, logs in, and creates the client's VAR wallet over the trading
// account and a native wallet for each other coin the VARDEX server lists.
// The refusals that need no DEX client come first, so a refused turn-on
// leaves no DEX data. A VARDEX server out of reach is found only after core
// has started; the refusal then removes the DEX data core made, and leaves
// the trading account, which a later turn-on reuses.
//
// Trading counts as on once the VAR wallet exists. From then on core keeps a
// connection to the VARDEX server, view-only until the wallet has an account.
// A turn-on cut short before that, with the DEX client already initialized
// from this wallet's seed, resumes; one initialized from another wallet's is
// refused.
//
// progress, if not nil, gets each stage, from another goroutine.
func (mgr *AssetsManager) TurnOnTrading(walletID int, spendingPass, startupPass string, progress func(TradingProgress)) (err error) {
	if !mgr.dex.turnOn.TryLock() {
		return ErrTradingTurningOn
	}
	defer mgr.dex.turnOn.Unlock()
	// Shutdown stops core, then waits for this lock: a turn-on after it
	// would write to wallets and a database about to close.
	mgr.dex.mu.Lock()
	closed := mgr.dex.closed
	mgr.dex.mu.Unlock()
	if closed {
		return errors.New("shutting down")
	}
	progress = logStages(progress)
	host := vardexHosts[mgr.NetType()]
	if host == "" {
		return ErrTradingNotAvailable
	}
	if _, on, err := mgr.tradingWallet(); err != nil {
		return err
	} else if on {
		return ErrTradingSetUp
	}
	w, ok := mgr.WalletWithID(walletID).(*dcr.Asset)
	if !ok {
		return errors.New(utils.ErrNotExist)
	}
	if w.IsWatchingOnlyWallet() {
		return ErrWatchOnly
	}
	if !mgr.IsStartupSecuritySet() {
		return ErrStartupPassphraseRequired
	}
	// The startup passphrase guards the spending passphrase core stores, so a
	// PIN is too weak for it.
	secType := sharedW.PassphraseTypePass
	mgr.ReadAppConfigValue(sharedW.StartupSecurityTypeConfigKey, &secType)
	if secType == sharedW.PassphraseTypePin {
		return ErrStartupPIN
	}
	if err := mgr.VerifyStartupPassphrase(startupPass); err != nil {
		return err
	}
	seed, err := mgr.DEXAppSeed(walletID, spendingPass)
	if err != nil {
		return err
	}
	if err := mgr.keptTradingAccount(w, spendingPass); err != nil {
		return err
	}
	acct, err := tradingAccount(w, spendingPass)
	if err != nil {
		return err
	}

	// A core running with trading off is a reset's, kept for its wait, and
	// holds no VAR wallet: stopped, so the start below opens this one's. Not
	// while it may still owe a blind cancel's preimage: the window comes from
	// the server's epochs, so it is capped (the sample and harness markets run
	// 6-15 s epochs).
	mgr.dex.mu.Lock()
	kept := mgr.dex.core != nil
	mgr.dex.mu.Unlock()
	if kept {
		cancelWait(time.Until(mgr.dex.resetCancelEnd), progress, mgr.coreDone())
		// A network switch shuts this manager down and keeps the process:
		// the hand-over below would replace the new network's.
		mgr.dex.mu.Lock()
		closed := mgr.dex.closed
		mgr.dex.mu.Unlock()
		if closed {
			return errors.New("shut down during the wait for a kept core's cancel")
		}
		// The wait is over: core's start and the config read below come
		// before the login reports its own stages.
		progress(TradingProgress{Stage: TradingStageLogin})
	}
	mgr.stopCore(false)
	// Before core starts: its start opens the VAR wallet it already holds.
	dcrw := w.Internal().DCR
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	c, err := mgr.startDEX()
	if err != nil {
		return err
	}
	// Core binds a VAR wallet it holds to the wallet handed over when it
	// started, so one left running by a turn-on that did not turn trading on
	// could bind another wallet's account at the next turn-on.
	var loggedIn time.Time
	defer func() {
		if err != nil && mgr.TradingWalletID() == -1 {
			// Uninitialized, core holds no seed, account or bond: its data
			// goes, so a later start or startup password change finds none.
			fresh := !c.IsInitialized()
			// Its login may have cancelled an order the server books and
			// core did not load, or could not fund.
			if !loggedIn.IsZero() {
				cancelWait(time.Until(loggedIn.Add(2*longestEpoch(c.Exchanges()))), progress, mgr.coreDone())
			}
			mgr.stopCore(false)
			// Core locks its wallets as it stops; this covers a lock that
			// failed there. An account already locked returns an error, ignored.
			_ = dcrw.LockAccount(context.Background(), acct)
			if fresh {
				if derr := mgr.deleteTradingData(); derr != nil {
					log.Errorf("Removing the DEX data of a turn-on that failed: %v", derr)
				}
			}
		}
	}()
	appPW := []byte(startupPass)
	// A turn-on cut short, or core's data kept from a trading wallet since
	// deleted, resumes only with the wallet core's seed came from: the DEX
	// app seed is that wallet's alone.
	initialized := c.IsInitialized()
	if initialized {
		coreSeed, err := c.ExportSeed(appPW)
		if err != nil {
			return fmt.Errorf("reading the DEX client's seed: %w", err)
		}
		if coreSeed != seed {
			return ErrTradingSetUp
		}
	}
	// Needs no credentials, so a server out of reach leaves core as it was.
	// Core's start connected an account or a view-only record it holds, and
	// refuses a second connection to its server: the config is read through
	// that one.
	xc, err := mgr.serverConfig(c, host)
	if err != nil {
		xc, err = c.GetDEXConfig(host, nil)
	}
	if err == nil && len(xc.Assets) == 0 && !xc.Disabled {
		// The connection holds no config when its server was out of reach at
		// core's start. A disabled account is never connected, and is enabled
		// only with trading on: its turn-on goes on without the config, and a
		// start once it is enabled creates the BTC and LTC wallets.
		err = errors.New("no config from the server")
	}
	if err != nil {
		return fmt.Errorf("reading the VARDEX server's config: %w", err)
	}
	if !initialized {
		if _, err := c.InitializeClient(appPW, &seed); err != nil {
			return fmt.Errorf("initializing the DEX client: %w", err)
		}
	}
	if err := loginReporting(c, appPW, progress); err != nil {
		return fmt.Errorf("logging in to the DEX client: %w", err)
	}
	loggedIn = time.Now()

	if c.WalletState(mon.BipID) == nil {
		err = c.CreateWallet(appPW, []byte(spendingPass), &core.WalletForm{
			AssetID: mon.BipID,
			Type:    mon.WalletTypeHost,
			Config:  map[string]string{},
		})
		if err != nil {
			return fmt.Errorf("creating the DEX's VAR wallet: %w", err)
		}
	} else if err := c.SetWalletPassword(appPW, mon.BipID, []byte(spendingPass)); err != nil {
		// A turn-on cut short after the VAR wallet: the spending passphrase
		// may have changed since, and core would unlock with the old one.
		return fmt.Errorf("updating the DEX's VAR wallet password: %w", err)
	}
	if err := mgr.keepTradingAccount(w, acct); err != nil {
		return err
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, walletID); err != nil {
		return fmt.Errorf("marking trading on: %w", err)
	}
	// Trading on, the query reads not deleted either way, and the trading
	// data's delete clears it first: a failure is only logged.
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletDeletedKey); err != nil && !errors.Is(err, storm.ErrNotFound) {
		log.Errorf("Clearing the trading wallet's delete: %v", err)
	}
	// From here on each step needs only the startup passphrase and skips what
	// is done, so a start with trading on can finish a turn-on cut short.
	addViewOnly(c, host)
	if err := createNativeWallets(c, appPW, xc.Assets); err != nil {
		return err
	}
	return mgr.discover(c, appPW, progress)
}

// discover waits for core's wallets to sync, then runs the VARDEX account's
// discovery, on every turn-on, as Skarb cannot tell whether the seed had an
// account: a seed restored into a fresh profile finds the server's bonds only
// so (plan step 7). Discovery needs a synced wallet for a bond's coin. An
// account found where core held none gets renewal on, as a first bond sets
// it: discovery leaves the target tier at 0; an account core held keeps its
// own. Its return is stored, for a start to finish one cut short.
func (mgr *AssetsManager) discover(c accountFinder, appPW []byte, progress func(TradingProgress)) error {
	if err := waitSyncs(c.WalletState, progress, mgr.coreDone(), time.Second); err != nil {
		return err
	}
	if progress != nil {
		progress(TradingProgress{Stage: TradingStageRestoring})
	}
	host := vardexHosts[mgr.NetType()]
	x, err := c.Exchange(host)
	held := err == nil && !x.ViewOnly
	var found bool
	// Retried, as the turn-on lock refuses a reset, delete or switch only
	// until discovery returns: with the server out of reach it waits, as
	// does a start's, until core stops. Each try runs only once core holds
	// the host's record, the view-only one added again if missing: discovery
	// on a connection of its own drops a suspended account's bond it skips,
	// which the record keeps.
	for {
		addViewOnly(c, host)
		if _, err = c.Exchange(host); err == nil {
			if x, found, err = c.DiscoverAccount(host, appPW, nil); err == nil {
				break
			}
		}
		log.Errorf("Restoring the VARDEX account, retrying in %v: %v", discoverRetry, err)
		select {
		case <-mgr.coreDone():
			return fmt.Errorf("restoring the VARDEX account: %w", err)
		case <-time.After(discoverRetry):
		}
	}
	if found && !held {
		// shortcut: a stop between the discovery and this leaves renewal
		// off, as a later start finds the account held; the Bond screen's
		// renewal switch turns it on. The live bonds discovery lists for the
		// account, which a found one holds: core's database, and its expired
		// list, can also hold the bonds of a key it skipped, whose coin is not
		// this account's.
		renewalOn(c, x.Auth.LiveBonds, host)
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingDiscoveredKey, true); err != nil {
		return fmt.Errorf("marking the VARDEX account restored: %w", err)
	}
	return nil
}

// discoverRetry is how long a failed discovery waits to try again.
var discoverRetry = 30 * time.Second

// accountFinder is core's part discover uses.
type accountFinder interface {
	bondRenewer
	viewOnlyAdder
	WalletState(assetID uint32) *core.WalletState
	DiscoverAccount(dexAddr string, appPW []byte, certI any) (*core.Exchange, bool, error)
}

// bondRenewer is core's part renewalOn uses.
type bondRenewer interface {
	UpdateBondOptions(form *core.BondOptionsForm) error
}

// renewalOn sets a discovered account's target tier to 1 in the asset of its
// bond; a failure is only logged: the bonds found are kept either way.
func renewalOn(c bondRenewer, bonds []*db.Bond, host string) {
	// Discovery leaves the account's bond asset 0, which is BTC's.
	assetID, ok := bondAssetToRenew(bonds)
	if !ok {
		log.Warnf("The restored VARDEX account holds no bond to renew")
		return
	}
	tier := uint64(1)
	if err := c.UpdateBondOptions(&core.BondOptionsForm{Host: host, TargetTier: &tier, BondAssetID: &assetID}); err != nil {
		log.Errorf("Turning bond renewal on for the restored VARDEX account: %v", err)
	}
}

// bondAssetToRenew is the asset of the unrefunded bond with the latest lock
// time.
func bondAssetToRenew(bonds []*db.Bond) (assetID uint32, ok bool) {
	var lockTime uint64
	for _, b := range bonds {
		// A prepaid bond, the server's grant, has no coin of its own. A bond
		// core found no key of is not this account's: a server listing
		// another's bond would pick the coin renewal posts in.
		if !b.Refunded && b.AssetID != account.PrepaidBondID && b.KeyIndex != math.MaxUint32 && (!ok || b.LockTime > lockTime) {
			assetID, lockTime, ok = b.AssetID, b.LockTime, true
		}
	}
	return assetID, ok
}

// waitSyncs reports the sync of each wallet core holds and runs, every poll,
// until each has synced, or quit closes: core stopped. A wallet held but not
// running is one that did not open, not waited for: a BTC or LTC one, as the
// VAR wallet's failure stops the turn-on.
func waitSyncs(state func(assetID uint32) *core.WalletState, progress func(TradingProgress), quit <-chan struct{}, poll time.Duration) error {
	for {
		var syncs []WalletSync
		synced := true
		for _, id := range append([]uint32{mon.BipID}, nativeWallets...) {
			st := state(id)
			if st == nil || !st.Running {
				continue
			}
			syncs = append(syncs, WalletSync{Symbol: coinSymbol(id), Progress: st.SyncProgress, Synced: st.Synced})
			synced = synced && st.Synced
		}
		if progress != nil {
			progress(TradingProgress{Stage: TradingStageSync, Syncs: syncs})
		}
		if synced {
			return nil
		}
		select {
		case <-quit:
			return errors.New("the DEX client stopped while its wallets synced")
		case <-time.After(poll):
		}
	}
}

// keptAccount names the trading account by its number and hashes of its
// extended public key and the default account's, which every wallet of the
// seed shares. Hashes, as the record outlives the wallet's delete: they match
// the keys and derive no address.
type keptAccount struct {
	Number  uint32
	Xpub    string
	Default string
}

func keyHash(k fmt.Stringer) string {
	h := sha256.Sum256([]byte(k.String()))
	return hex.EncodeToString(h[:])
}

// keepTradingAccount stores the trading account, for keptTradingAccount.
func (mgr *AssetsManager) keepTradingAccount(w *dcr.Asset, acct uint32) error {
	ctx := context.Background()
	xpub, err := w.Internal().DCR.AccountXpub(ctx, acct)
	if err != nil {
		return fmt.Errorf("reading the trading account's key: %w", err)
	}
	def, err := w.Internal().DCR.AccountXpub(ctx, 0)
	if err != nil {
		return fmt.Errorf("reading the default account's key: %w", err)
	}
	kept := keptAccount{Number: acct, Xpub: keyHash(xpub), Default: keyHash(def)}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingAccountXpubKey, kept); err != nil {
		return fmt.Errorf("storing the trading account's key: %w", err)
	}
	return nil
}

// keptTradingAccount marks as w's trading account, renamed Trading, the
// account keepTradingAccount stored, when w is a wallet of the same seed (its
// default account's key matches): w is restored from the seed of the trading
// wallet core's data was kept from, and core's swaps and bonds refund only to
// that account's keys. The accounts up to it are made when the restore's
// sync did not discover them (a sync run locked discovers none). A wallet
// with a trading account keeps it; one of another seed gets a new one.
func (mgr *AssetsManager) keptTradingAccount(w *dcr.Asset, spendingPass string) error {
	if w.ReadInt32ConfigValueForKey(tradingAccountKey, -1) != -1 {
		return nil
	}
	var kept keptAccount
	if err := mgr.params.DB.Get(appConfigBucketName, tradingAccountXpubKey, &kept); errors.Is(err, storm.ErrNotFound) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reading the kept trading account's key: %w", err)
	}
	ctx, _ := w.ShutdownContextWithCancel()
	dcrw := w.Internal().DCR
	if def, err := dcrw.AccountXpub(ctx, 0); err != nil || keyHash(def) != kept.Default {
		return err
	}
	if _, err := dcrw.AccountName(ctx, kept.Number); err != nil {
		if err := dcrw.Unlock(ctx, []byte(spendingPass), nil); err != nil {
			return err
		}
		defer dcrw.Lock()
		accts, err := dcrw.Accounts(ctx)
		if err != nil {
			return err
		}
		var n uint32 // the last account made
		for _, a := range accts.Accounts {
			if a.AccountNumber < udb.ImportedAddrAccount && a.AccountNumber > n {
				n = a.AccountNumber
			}
		}
		// Named as the sync names the accounts it discovers.
		for n < kept.Number {
			if n, err = dcrw.NextAccount(ctx, fmt.Sprintf("account-%d", n+1)); err != nil {
				return fmt.Errorf("making the kept trading account: %w", err)
			}
		}
	}
	if xpub, err := dcrw.AccountXpub(ctx, kept.Number); err != nil || keyHash(xpub) != kept.Xpub {
		return fmt.Errorf("account %d is not the kept trading account (%v)", kept.Number, err)
	}
	if err := dcrw.RenameAccount(ctx, kept.Number, tradingAccountName); err != nil {
		log.Warnf("Naming the restored trading account %d: %v", kept.Number, err)
	}
	w.SetInt32ConfigValueForKey(tradingAccountKey, int32(kept.Number))
	return nil
}

// serverConfig is core's Exchange for host. Core's start connects a stored
// view-only record in the background, so this waits up to 30 seconds for that
// one's config: it comes within a few seconds from a server in reach, and
// nothing tells a server out of reach from a slow one. An account's connection
// has its config by the end of core's start, or a server out of reach.
func (mgr *AssetsManager) serverConfig(c *core.Core, host string) (*core.Exchange, error) {
	quit := mgr.coreDone()
	for tries := 0; ; tries++ {
		x, err := c.Exchange(host)
		if err != nil || !x.ViewOnly || x.Disabled || len(x.Assets) > 0 || tries == 120 {
			return x, err
		}
		sleep(250*time.Millisecond, quit)
		select {
		case <-quit:
			return x, nil
		default:
		}
	}
}

// addViewOnly adds a view-only connection to the VARDEX server when core
// holds none, so Markets has pairs and prices before a first bond. Core keeps
// it through restarts, and a bond or a discovered account makes it the
// account's. Core stores nothing when the server is out of reach, so a
// failure is only logged: the next start, and each discovery try, tries
// again.
func addViewOnly(c viewOnlyAdder, host string) {
	if _, err := c.Exchange(host); err == nil {
		return
	}
	// No password, with which core would look for an account itself.
	if err := c.AddDEX(nil, host, nil); err != nil {
		log.Errorf("Adding the view-only connection to the VARDEX server: %v", err)
	}
}

// viewOnlyAdder is core's part addViewOnly uses.
type viewOnlyAdder interface {
	Exchange(host string) (*core.Exchange, error)
	AddDEX(appPW []byte, dexAddr string, certI any) error
}

// logStages logs each stage of a turn-on or a start as it begins, once for a
// stage reported again and again, and passes every report on to progress, if
// not nil. Reports come from more than one goroutine.
func logStages(progress func(TradingProgress)) func(TradingProgress) {
	var mu sync.Mutex
	var last string
	return func(p TradingProgress) {
		mu.Lock()
		if p.Stage != last {
			last = p.Stage
			log.Infof("Trading progress: %s", p.Stage)
		}
		mu.Unlock()
		if progress != nil {
			progress(p)
		}
	}
}

// createNativeWallets creates core's native wallet for each coin of
// nativeWallets the server lists that core does not hold yet.
func createNativeWallets(c *core.Core, appPW []byte, listed map[uint32]*dex.Asset) error {
	for _, assetID := range nativeWallets {
		if listed[assetID] == nil || c.WalletState(assetID) != nil {
			continue
		}
		err := c.CreateWallet(appPW, nil, &core.WalletForm{AssetID: assetID, Type: "SPV", Config: map[string]string{}})
		if err != nil {
			return fmt.Errorf("creating the DEX's %s wallet: %w", dex.BipIDSymbol(assetID), err)
		}
	}
	return nil
}

// StartTrading starts the DEX client at app start, after OpenWallets with the
// same startup passphrase. With trading off it does nothing. With trading on
// it hands core the trading wallet, starts core, logs in and unlocks each
// wallet core holds; the wallet pages wait for it, and on an error core
// stops. It then adds the view-only connection to the VARDEX server if core
// holds no connection, and creates any native wallet a turn-on cut short left
// out, failing on neither. Adding the connection waits on a server that does
// not answer: up to a minute for the handshake and another for its config. The
// wallets wait up to 30 seconds for a stored connection's config.
//
// progress, if not nil, gets each stage, from another goroutine.
func (mgr *AssetsManager) StartTrading(startupPass string, progress func(TradingProgress)) error {
	mgr.dex.turnOn.Lock()
	if err := mgr.startTrading(startupPass, progress); err != nil {
		mgr.dex.turnOn.Unlock()
		return err
	}
	mgr.dex.mu.Lock()
	c := mgr.dex.core
	mgr.dex.mu.Unlock()
	var discovered bool
	if err := mgr.params.DB.Get(appConfigBucketName, tradingDiscoveredKey, &discovered); err != nil && !errors.Is(err, storm.ErrNotFound) {
		log.Errorf("Reading whether the VARDEX account was restored: %v", err)
		discovered = true
	}
	if c == nil || discovered {
		mgr.dex.turnOn.Unlock()
		return nil
	}
	// A turn-on cut short before discovery returned: discovery waits for the
	// wallets' syncs, and the wallet pages, which start the VAR wallet's,
	// wait for this call. Until it returns, the turn-on lock refuses a
	// reset, delete or switch.
	go func() {
		defer mgr.dex.turnOn.Unlock()
		if err := mgr.discover(c, []byte(startupPass), nil); err != nil {
			log.Errorf("Finishing the VARDEX account's restore: %v", err)
		}
	}()
	return nil
}

// startTrading is StartTrading, its caller holding the turn-on lock.
func (mgr *AssetsManager) startTrading(startupPass string, progress func(TradingProgress)) (err error) {
	walletID, on, err := mgr.tradingWallet()
	if err != nil || !on {
		return err
	}
	progress = logStages(progress)
	w, ok := mgr.WalletWithID(walletID).(*dcr.Asset)
	acct := int32(-1)
	if ok && w.WalletOpened() {
		acct = w.ReadInt32ConfigValueForKey(tradingAccountKey, -1)
	}
	if acct < 0 {
		return ErrTradingWalletUnusable
	}
	dcrw := w.Internal().DCR
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, uint32(acct))
	c, err := mgr.startDEX()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			mgr.stopCore(false)
			_ = dcrw.LockAccount(context.Background(), uint32(acct))
		}
	}()
	appPW := []byte(startupPass)
	if err := loginReporting(c, appPW, progress); err != nil {
		return fmt.Errorf("logging in to the DEX client: %w", err)
	}
	if err := openDEXWallets(c, appPW); err != nil {
		return err
	}
	host := vardexHosts[mgr.NetType()]
	addViewOnly(c, host)
	if !slices.ContainsFunc(nativeWallets, func(id uint32) bool { return c.WalletState(id) == nil }) {
		return nil // nothing to finish
	}
	if x, err := mgr.serverConfig(c, host); err != nil || len(x.Assets) == 0 {
		// The server is out of reach, or the account disabled: a later start
		// finishes them.
		log.Warnf("No VARDEX server config to finish the DEX's wallets")
	} else if werr := finishNativeWallets(c, appPW, mgr.dexDir(), x.Assets); werr != nil {
		log.Errorf("Finishing the DEX's wallets: %v", werr)
	}
	return nil
}

// finishNativeWallets is createNativeWallets for a start. A coin with no
// wallet stored in core, but with its folder there, is a creation cut short:
// core stores the wallet only after btcwallet writes its files, which the
// create then refuses. The folder moves aside, inside core's data so a reset
// deletes it, and the wallet is created again from the DEX app seed. A stored
// wallet is held by core even with its files broken, and is left alone. Core
// holds no VAR wallet when it could not read its wallets back (it reads them
// in key order, VAR's after BTC's and LTC's): nothing moves then.
func finishNativeWallets(c *core.Core, appPW []byte, dexDir string, listed map[uint32]*dex.Asset) error {
	listed = maps.Clone(listed)
	for _, assetID := range nativeWallets {
		if listed[assetID] == nil || c.WalletState(assetID) != nil || c.WalletState(mon.BipID) == nil {
			continue
		}
		dir := filepath.Join(dexDir, "assetdb", dex.BipIDSymbol(assetID))
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			// The other coin's wallet is still created.
			log.Errorf("Reading the DEX's %s wallet folder: %v", dex.BipIDSymbol(assetID), err)
			delete(listed, assetID)
			continue
		}
		aside := fmt.Sprintf("%s-cut-%d", dir, time.Now().UnixNano())
		log.Infof("Moving aside %s, left by a creation of the DEX's %s wallet cut short", dir, dex.BipIDSymbol(assetID))
		if err := os.Rename(dir, aside); err != nil {
			log.Errorf("Moving aside the DEX's %s wallet folder: %v", dex.BipIDSymbol(assetID), err)
			delete(listed, assetID)
		}
	}
	return createNativeWallets(c, appPW, listed)
}

// openDEXWallets unlocks core's wallets after a login. Login unlocks only the
// wallets its active orders need and, with a target tier set, the bond
// asset's; a refund needs its own unlocked. A BTC or LTC wallet that fails
// to connect is left closed, as one core failed to load: trading runs without
// it, and the reset applies the rules of a wallet that did not open.
func openDEXWallets(c *core.Core, appPW []byte) error {
	for _, assetID := range append([]uint32{mon.BipID}, nativeWallets...) {
		if c.WalletState(assetID) == nil {
			continue
		}
		if err := c.OpenWallet(assetID, appPW); err != nil {
			if assetID != mon.BipID && notOpened(c.WalletState(assetID)) {
				log.Errorf("The DEX's %s wallet did not connect: %v", dex.BipIDSymbol(assetID), err)
				continue
			}
			if assetID == mon.BipID && errors.Is(err, werrors.Passphrase) {
				err = fmt.Errorf("%w: %w", ErrTradingPasswordMismatch, err)
			}
			return fmt.Errorf("unlocking the DEX's %s wallet: %w", dex.BipIDSymbol(assetID), err)
		}
	}
	return nil
}

// tradingWallet reads the trading wallet's ID. A failed read is an error, not
// trading off: at start, a silent off would leave a swap in flight unwatched.
func (mgr *AssetsManager) tradingWallet() (walletID int, on bool, err error) {
	err = mgr.params.DB.Get(appConfigBucketName, tradingWalletKey, &walletID)
	if errors.Is(err, storm.ErrNotFound) {
		return -1, false, nil
	}
	if err != nil {
		return -1, false, fmt.Errorf("reading the trading wallet: %w", err)
	}
	return walletID, true, nil
}

// tradingAccount returns the wallet's trading account, creating it the first
// time, and makes sure its own passphrase is the spending passphrase. The
// account is marked as soon as it exists, so a turn-on cut short before its
// passphrase is set finishes it at the next try instead of making another.
func tradingAccount(w *dcr.Asset, spendingPass string) (uint32, error) {
	ctx, _ := w.ShutdownContextWithCancel()
	dcrw := w.Internal().DCR
	pass := []byte(spendingPass)
	acct := w.ReadInt32ConfigValueForKey(tradingAccountKey, -1)
	if acct == -1 {
		if err := dcrw.Unlock(ctx, pass, nil); err != nil {
			return 0, err
		}
		defer dcrw.Lock()
		n, err := nextFreeAccount(ctx, dcrw)
		if err != nil {
			return 0, err
		}
		w.SetInt32ConfigValueForKey(tradingAccountKey, int32(n))
		if w.ReadInt32ConfigValueForKey(tradingAccountKey, -1) != int32(n) {
			return 0, fmt.Errorf("account %d created, but marking it as the trading account failed", n)
		}
		acct = int32(n)
	}
	has, err := dcrw.AccountHasPassphrase(ctx, uint32(acct))
	if err != nil {
		return 0, err
	}
	if !has {
		if err := dcrw.Unlock(ctx, pass, nil); err != nil {
			return 0, err
		}
		defer dcrw.Lock()
		if err := dcrw.SetAccountPassphrase(ctx, uint32(acct), pass); err != nil {
			return 0, err
		}
	}
	// A spending passphrase changed since the account got its own passphrase
	// would leave core unable to unlock it.
	if err := dcrw.UnlockAccount(ctx, uint32(acct), pass); err != nil {
		return 0, err
	}
	return uint32(acct), dcrw.LockAccount(ctx, uint32(acct))
}

// ChangeSpendingPassphrase changes a wallet's spending passphrase. A wallet
// with a trading account also gets the new one as that account's own
// passphrase, trading on or off; the trading wallet also gets it as the
// password the DEX client stores for its VAR wallet, which needs the startup
// passphrase. If a step fails, the steps before it are undone, so the wallet
// is as it was. A turn-on running refuses it with ErrTradingTurningOn.
func (mgr *AssetsManager) ChangeSpendingPassphrase(walletID int, oldPass, newPass, startupPass string, passType int32) (err error) {
	asset := mgr.WalletWithID(walletID)
	if asset == nil {
		return errors.New(utils.ErrNotExist)
	}
	w, ok := asset.(*dcr.Asset)
	if !ok {
		return asset.ChangePrivatePassphraseForWallet(oldPass, newPass, passType)
	}
	// Not waited for: a turn-on may wait for a first sync or the server for
	// hours. Taken first, as Shutdown stops core, which ends a turn-on, only
	// once no change holds passChange.
	if !mgr.dex.turnOn.TryLock() {
		return ErrTradingTurningOn
	}
	defer mgr.dex.turnOn.Unlock()
	mgr.passChange.Lock()
	defer mgr.passChange.Unlock()
	tradingID, on, err := mgr.tradingWallet()
	if err != nil {
		return err
	}
	acct := w.ReadInt32ConfigValueForKey(tradingAccountKey, -1)
	dexToo := on && tradingID == walletID
	if dexToo && acct < 0 {
		return ErrTradingWalletUnusable
	}

	oldType := w.GetPrivatePassphraseType()
	if err := w.ChangePrivatePassphraseForWallet(oldPass, newPass, passType); err != nil {
		return err
	}
	// The undos run in reverse: the account goes back before the wallet.
	undo := []func() error{func() error { return w.ChangePrivatePassphraseForWallet(newPass, oldPass, oldType) }}
	defer func() {
		for i := len(undo) - 1; i >= 0 && err != nil; i-- {
			if uerr := undo[i](); uerr != nil {
				log.Errorf("Restoring wallet %d after a failed spending passphrase change: %v", walletID, uerr)
			}
		}
	}()
	if acct >= 0 {
		rekeyed, err := setAccountPassphrase(w, uint32(acct), oldPass, newPass)
		if err != nil {
			return err
		}
		if rekeyed {
			undo = append(undo, func() error {
				_, err := setAccountPassphrase(w, uint32(acct), newPass, oldPass)
				return err
			})
		}
	}
	if !dexToo {
		return nil
	}
	return mgr.setDEXWalletPassword(w, uint32(acct), startupPass, newPass)
}

// setAccountPassphrase sets the trading account's own passphrase from old to
// new, leaving the account locked or unlocked as it was. An account with no
// passphrase of its own yet is left as it is: turning trading on sets it.
func setAccountPassphrase(w *dcr.Asset, acct uint32, oldPass, newPass string) (set bool, err error) {
	ctx, _ := w.ShutdownContextWithCancel()
	dcrw := w.Internal().DCR
	if has, err := dcrw.AccountHasPassphrase(ctx, acct); err != nil || !has {
		return false, err
	}
	unlocked, err := dcrw.AccountUnlocked(ctx, acct)
	if err != nil {
		return false, err
	}
	if !unlocked {
		if err := dcrw.UnlockAccount(ctx, acct, []byte(oldPass)); err != nil {
			return false, err
		}
		defer dcrw.LockAccount(ctx, acct)
	}
	if err := dcrw.SetAccountPassphrase(ctx, acct, []byte(newPass)); err != nil {
		return false, err
	}
	return true, nil
}

// setDEXWalletPassword sets the password the DEX client stores for its VAR
// wallet, starting the client for it if it is not running. Core also unlocks
// with a decrypted copy it keeps, before each swap, redeem and refund: with
// the account locked, OpenWallet decrypts and keeps the new one. Once the
// stored password is set the change is complete, so a failed refresh of the
// copy is logged, not returned.
func (mgr *AssetsManager) setDEXWalletPassword(w *dcr.Asset, acct uint32, startupPass, pass string) error {
	ctx, _ := w.ShutdownContextWithCancel()
	dcrw := w.Internal().DCR
	appPW := []byte(startupPass)
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	mgr.dex.mu.Lock()
	running := mgr.dex.core != nil
	mgr.dex.mu.Unlock()
	ran, err := mgr.withDEX(func(c *core.Core) error {
		if err := c.SetWalletPassword(appPW, mon.BipID, []byte(pass)); err != nil {
			return fmt.Errorf("updating the DEX's VAR wallet password: %w", err)
		}
		// Core locks the account again itself if it found it locked.
		unlocked, err := dcrw.AccountUnlocked(ctx, acct)
		if err == nil && unlocked {
			err = dcrw.LockAccount(ctx, acct)
		}
		if err == nil {
			err = c.OpenWallet(mon.BipID, appPW)
		}
		if err != nil {
			log.Errorf("Refreshing the DEX's copy of its VAR wallet password: %v", err)
		}
		return nil
	})
	if !running {
		// A client started for this locks its wallets as it stops; this
		// covers a lock that failed there.
		_ = dcrw.LockAccount(ctx, acct)
	}
	if err == nil && !ran {
		err = ErrTradingWalletUnusable
	}
	return err
}

// nextFreeAccount creates the trading account under the first name of
// "Trading", "Trading 2", ... that no account of the wallet holds.
func nextFreeAccount(ctx context.Context, dcrw *wallet.Wallet) (uint32, error) {
	for i := 1; ; i++ {
		name := tradingAccountName
		if i > 1 {
			name = fmt.Sprintf("%s %d", tradingAccountName, i)
		}
		n, err := dcrw.NextAccount(ctx, name)
		if !werrors.Is(err, werrors.Exist) {
			return n, err
		}
	}
}

// startDEX starts the network's DEX client, once, with its data under the
// network's root and no fiat rate sources.
func (mgr *AssetsManager) startDEX() (*core.Core, error) {
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	if mgr.dex.closed {
		return nil, errors.New("shutting down")
	}
	if mgr.dex.core != nil {
		return mgr.dex.core, nil
	}
	if err := os.MkdirAll(mgr.dexDir(), 0o700); err != nil {
		return nil, err
	}
	c, err := core.New(&core.Config{
		DBPath:        filepath.Join(mgr.dexDir(), "dexc.db"),
		Net:           dexNets[mgr.NetType()],
		Logger:        dex.NewLogger("CORE", slog.LevelInfo, dexLogWriter),
		NoRateSources: true,
	})
	if err != nil {
		return nil, fmt.Errorf("starting the DEX client: %w", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	<-c.Ready()
	select {
	case <-done: // Run failed to start; it has logged why.
		stop()
		return nil, errors.New("the DEX client failed to start")
	default:
	}
	mgr.dex.core, mgr.dex.stop, mgr.dex.done = c, stop, done
	return c, nil
}

// stopDEX stops the DEX client, if one runs, and waits for it; none starts
// after it.
func (mgr *AssetsManager) stopDEX() { mgr.stopCore(true) }

// waitTurnOn waits for a turn-on, or another holder of the turn-on lock, to
// end. With core stopped first, a turn-on's core calls fail at once.
func (mgr *AssetsManager) waitTurnOn() {
	mgr.dex.turnOn.Lock()
	mgr.dex.turnOn.Unlock() //nolint:staticcheck // waits for a holder
}

// stopCore stops the DEX client, if one runs, and waits for it. With final
// set, no client starts after it.
func (mgr *AssetsManager) stopCore(final bool) {
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	mgr.dex.closed = mgr.dex.closed || final
	if mgr.dex.core == nil {
		return
	}
	mgr.dex.stop()
	<-mgr.dex.done
	mgr.dex.core = nil
}

// coreDone is the running DEX client's done channel, closed when it stops:
// Shutdown stops it without the turn-on lock, and a wait for a core gone is
// over. With none running it is the last one's, already closed.
func (mgr *AssetsManager) coreDone() <-chan struct{} {
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	return mgr.dex.done
}

// hostSyncer is the sync handed to the DEX with the trading wallet. Skarb
// starts a new SPV syncer on each sync start, which is the wallet's network
// backend while it runs, so each call goes to the syncer running then. With
// sync off, calls fail as the wallet's own do, and the DEX sees no peers.
type hostSyncer struct{ w *wallet.Wallet }

var _ mon.HostSyncer = hostSyncer{}

func (s hostSyncer) backend() (wallet.NetworkBackend, error) { return s.w.NetworkBackend() }

// withDEX runs fn on the DEX client: the running one, or, if DEX data exists,
// one started for fn and stopped after it. ran is false with no DEX data.
func (mgr *AssetsManager) withDEX(fn func(c *core.Core) error) (ran bool, err error) {
	mgr.dex.mu.Lock()
	c := mgr.dex.core
	mgr.dex.mu.Unlock()
	if c != nil {
		return true, fn(c)
	}
	if _, err := os.Stat(filepath.Join(mgr.dexDir(), "dexc.db")); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	// Trading off, no wallet handed over: the last hand-over may be another
	// wallet's, from a turn-on refused. Trading on, it is the trading
	// wallet's, from the start: a turn-on is refused before its hand-over.
	if _, on, err := mgr.tradingWallet(); err != nil {
		return false, err
	} else if !on {
		mon.SetHostWallet(nil, nil, 0)
	}
	if c, err = mgr.startDEX(); err != nil {
		return false, err
	}
	defer mgr.stopCore(false)
	return true, fn(c)
}

// guardStartupChange applies a startup passphrase change to the DEX client,
// whose app password it is, once core holds credentials: trading on, or a
// turn-on cut short. It refuses a removal and a PIN there, and any change
// while a turn-on or another trading step holds the turn-on lock: a turn-on
// started mid-change would log core in with the passphrase Skarb is
// replacing. undo reverts the DEX client's password, for a change Skarb then
// fails to store. Without an error the lock stays held: the caller calls
// unlock once it has stored the change or undone it.
func (mgr *AssetsManager) guardStartupChange(oldPass, newPass string, newType int32) (undo, unlock func(), err error) {
	if !mgr.dex.turnOn.TryLock() {
		return nil, nil, ErrTradingTurningOn
	}
	defer func() {
		if err != nil {
			mgr.dex.turnOn.Unlock()
		}
	}()
	_, err = mgr.withDEX(func(c *core.Core) error {
		if !c.IsInitialized() {
			return nil
		}
		if newPass == "" {
			return ErrStartupPassphraseInUse
		}
		if newType == sharedW.PassphraseTypePin {
			return ErrStartupPIN
		}
		if err := c.ChangeAppPass([]byte(oldPass), []byte(newPass)); err != nil {
			// Core already on the new password, from a change cut short
			// before Skarb stored it: repeating the change repairs it.
			if c.ChangeAppPass([]byte(newPass), []byte(newPass)) != nil {
				return fmt.Errorf("changing the DEX client's password: %w", err)
			}
		}
		undo = func() {
			_, err := mgr.withDEX(func(c *core.Core) error {
				return c.ChangeAppPass([]byte(newPass), []byte(oldPass))
			})
			if err != nil {
				log.Errorf("Reverting the DEX client's password: %v", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if undo == nil {
		undo = func() {}
	}
	return undo, mgr.dex.turnOn.Unlock, nil
}

// coreLoginStages maps the stages core's Login reports to Skarb's.
var coreLoginStages = map[string]string{
	"Verifying credentials...":     TradingStageCredentials,
	"Connecting wallets...":        TradingStageWallets,
	"Resuming active trades...":    TradingStageSwaps,
	"Connecting to DEX servers...": TradingStageServer,
}

// loginReporting runs core's Login, passing each stage it reports to progress.
func loginReporting(c *core.Core, appPW []byte, progress func(TradingProgress)) error {
	progress(TradingProgress{Stage: TradingStageLogin})
	feed := c.NotificationFeed()
	done := make(chan struct{})
	go func() {
		for {
			select {
			case n := <-feed.C:
				if s, ok := coreLoginStages[n.Details()]; ok && n.Type() == core.NoteTypeLogin {
					progress(TradingProgress{Stage: s})
				}
			case <-done:
				return
			}
		}
	}()
	defer func() { close(done); feed.ReturnFeed() }()
	return c.Login(appPW)
}

// tradingGuard refuses what trading forbids for one wallet's trading account:
// tickets while trading is on; any send while core is not running (a start
// that went on without trading); a VAR send larger than core's available VAR,
// or made before core has set its bond reserve or reached the server. It reads
// the state at each call; a failed balance read refuses, and no VARDEX account
// (no connection, Exchange's only error, or a view-only one) means no bond to
// keep.
type tradingGuard struct {
	mgr *AssetsManager
	w   *dcr.Asset
}

// tradingAccount is the account guarded on w: -1 with trading off or on
// another wallet.
func (g tradingGuard) tradingAccount() (int32, error) {
	walletID, on, err := g.mgr.tradingWallet()
	if err != nil || !on || walletID != g.w.GetWalletID() {
		return -1, err
	}
	var acct int32 // written at turn-on before the marker, so a failed read refuses
	if err := g.w.ReadUserConfigValue(tradingAccountKey, &acct); err != nil {
		return -1, fmt.Errorf("reading the trading account: %w", err)
	}
	return acct, nil
}

func (g tradingGuard) CheckTickets(account uint32) error {
	acct, err := g.tradingAccount()
	if err != nil {
		return err
	}
	if acct >= 0 && uint32(acct) == account {
		return ErrTradingAccountTickets
	}
	return nil
}

func (g tradingGuard) CheckSend(account uint32, coinType cointype.CoinType, atoms int64) error {
	acct, err := g.tradingAccount()
	if err != nil || acct < 0 || uint32(acct) != account {
		return err
	}
	g.mgr.dex.mu.Lock()
	c := g.mgr.dex.core
	g.mgr.dex.mu.Unlock()
	if c == nil {
		return ErrTradingNotRunning
	}
	if coinType.IsSKA() { // core funds and reserves only VAR
		return nil
	}
	bal, err := c.AssetBalance(mon.BipID)
	if err != nil {
		return fmt.Errorf("reading the DEX's VAR balance: %w", err)
	}
	// A disabled account renews no bond: the way out when the server is gone.
	// The reserve reported is capped at the available VAR, the rest is the
	// deficit: both zero means core has set none.
	if x, err := c.Exchange(vardexHosts[g.mgr.NetType()]); err == nil && !x.ViewOnly && !x.Disabled && bal.BondReserves+bal.ReservesDeficit == 0 {
		if len(x.Assets) == 0 { // no server config: renewal and its bond asset are unknown
			return ErrTradingNoServer
		}
		if x.Auth.TargetTier > 0 && x.Auth.BondAssetID == mon.BipID {
			return ErrTradingNoBondReserve
		}
	}
	if atoms > int64(bal.Available) {
		return &TradingSendOverError{Available: int64(bal.Available)}
	}
	return nil
}

// setTradingGuard guards every wallet Skarb loads or creates: trading may be
// turned on with any of them, and the guard reads that at each call.
func (mgr *AssetsManager) setTradingGuard(wallet sharedW.Asset) {
	if w, ok := wallet.(*dcr.Asset); ok {
		w.SetTradingGuard(tradingGuard{mgr: mgr, w: w})
	}
}
