//go:build !android && !ios

package libwallet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"github.com/decred/slog"
	werrors "github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/wallet"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// vardexHosts is the VARDEX server of each network. Core takes its TLS
// certificate from its CertStore. A network with none has no trading.
var vardexHosts = map[utils.NetworkType]string{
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
)

// nativeWallets are the coins the DEX trades through DCRDEX's native SPV
// wallets, created at turn-on for each one the VARDEX server lists.
var nativeWallets = []uint32{btc.BipID, ltc.BipID}

// dexState is the DEX client of the manager's network: none until trading is
// turned on, or at start with trading on.
type dexState struct {
	turnOn sync.Mutex // held through a turn-on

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
	id := -1
	mgr.ReadAppConfigValue(tradingWalletKey, &id)
	return id
}

// TurnOnTrading turns trading on with a wallet: it gives the wallet a trading
// account whose own passphrase is the spending passphrase, initializes the
// DEX client with the wallet's DEX app seed and the startup passphrase as its
// password, logs in, and creates the client's VAR wallet over the trading
// account and a native wallet for each other coin the VARDEX server lists.
// The refusals that need no DEX client come first, so a refused turn-on
// leaves no DEX data, and so does a VARDEX server out of reach.
//
// Trading counts as on once the VAR wallet exists. A turn-on cut short
// before that, with the DEX client already initialized from this wallet's
// seed, resumes; one initialized from another wallet's is refused.
func (mgr *AssetsManager) TurnOnTrading(walletID int, spendingPass, startupPass string) (err error) {
	if !mgr.dex.turnOn.TryLock() {
		return ErrTradingTurningOn
	}
	defer mgr.dex.turnOn.Unlock()
	host := vardexHosts[mgr.NetType()]
	if host == "" {
		return ErrTradingNotAvailable
	}
	if mgr.TradingWalletID() != -1 {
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
	acct, err := tradingAccount(w, spendingPass)
	if err != nil {
		return err
	}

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
	defer func() {
		if err != nil && mgr.TradingWalletID() == -1 {
			mgr.stopCore(false)
			// Core may have unlocked the account and does not lock it as it
			// stops; an account already locked returns an error, ignored.
			_ = dcrw.LockAccount(context.Background(), acct)
		}
	}()
	// Needs no credentials, so a server out of reach leaves core as it was.
	xc, err := c.GetDEXConfig(host, nil)
	if err != nil {
		return fmt.Errorf("reading the VARDEX server's config: %w", err)
	}
	appPW := []byte(startupPass)
	if c.IsInitialized() {
		// A turn-on cut short resumes only with the wallet core's seed came
		// from: the DEX app seed is that wallet's alone.
		coreSeed, err := c.ExportSeed(appPW)
		if err != nil {
			return fmt.Errorf("reading the DEX client's seed: %w", err)
		}
		if coreSeed != seed {
			return ErrTradingSetUp
		}
		if err := c.Login(appPW); err != nil {
			return fmt.Errorf("logging in to the DEX client: %w", err)
		}
	} else {
		if _, err := c.InitializeClient(appPW, &seed); err != nil {
			return fmt.Errorf("initializing the DEX client: %w", err)
		}
		if err := c.Login(appPW); err != nil {
			return fmt.Errorf("logging in to the DEX client: %w", err)
		}
	}

	if c.WalletState(mon.BipID) == nil {
		err = c.CreateWallet(appPW, []byte(spendingPass), &core.WalletForm{
			AssetID: mon.BipID,
			Type:    mon.WalletTypeHost,
			Config:  map[string]string{},
		})
		if err != nil {
			return fmt.Errorf("creating the DEX's VAR wallet: %w", err)
		}
	}
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, walletID); err != nil {
		return fmt.Errorf("marking trading on: %w", err)
	}
	// From here on each step needs only the startup passphrase and skips what
	// is done, so a start with trading on can finish a turn-on cut short.
	for _, assetID := range nativeWallets {
		if xc.Assets[assetID] == nil || c.WalletState(assetID) != nil {
			continue
		}
		err := c.CreateWallet(appPW, nil, &core.WalletForm{AssetID: assetID, Type: "SPV", Config: map[string]string{}})
		if err != nil {
			return fmt.Errorf("creating the DEX's %s wallet: %w", dex.BipIDSymbol(assetID), err)
		}
	}
	return nil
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

// hostSyncer is the sync handed to the DEX with the trading wallet. Skarb
// starts a new SPV syncer on each sync start, which is the wallet's network
// backend while it runs, so each call goes to the syncer running then. With
// sync off, calls fail as the wallet's own do, and the DEX sees no peers.
type hostSyncer struct{ w *wallet.Wallet }

var _ mon.HostSyncer = hostSyncer{}

func (s hostSyncer) backend() (wallet.NetworkBackend, error) { return s.w.NetworkBackend() }
