//go:build !android && !ios

package libwallet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	"decred.org/dcrdex/dex"
	"github.com/asdine/storm"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// CheckTradingReset checks what a reset of the trading data would hit,
// without deleting anything: the confirm shows its dust lines. It refuses as
// ResetTrading does.
func (mgr *AssetsManager) CheckTradingReset(startupPass string) (dust []TradingCoin, err error) {
	return mgr.resetTrading(startupPass, false)
}

// ResetTrading deletes this network's trading data: core's database with its
// order history, and the BTC and LTC wallets core created. Trading is then
// off, and core is next initialized from the wallet trading is turned on
// with. The trading account and its mark stay in the wallet.
//
// It is refused while a turn-on runs, or with trading on while core's BTC or
// LTC wallet has not synced (ErrTradingTurningOn; with trading off that wait
// is listed as Syncing in *TradingResetBlockedError), after a start that went
// on without trading (ErrTradingNotRunning: no login, so no bond check), with
// a startup passphrase core's login refuses, and while core has an order or a match
// active, a bond not refunded, bond renewal on, or a BTC or LTC balance it
// can send (*TradingResetBlockedError), and an active order of a coin whose
// wallet core did not open or connect (read logged out from core's database,
// as core leaves an order out of memory when it did not load its wallet), and,
// read after core stopped, a bond stored since; trading, if it was on, then
// starts again. A balance too small to send is returned as dust, and a BTC or
// LTC wallet core created but did not open or connect is returned unread; both
// are deleted with the rest.
func (mgr *AssetsManager) ResetTrading(startupPass string) error {
	_, err := mgr.resetTrading(startupPass, true)
	return err
}

func (mgr *AssetsManager) resetTrading(startupPass string, del bool) (dust []TradingCoin, err error) {
	if !mgr.dex.turnOn.TryLock() {
		return nil, ErrTradingTurningOn
	}
	defer mgr.dex.turnOn.Unlock()
	_, on, err := mgr.tradingWallet()
	if err != nil {
		return nil, err
	}
	mgr.dex.mu.Lock()
	c := mgr.dex.core
	mgr.dex.mu.Unlock()
	kept := c != nil
	loggedIn := false // core, in this call
	listed := false   // an order, by core's database
	if on && c == nil {
		return nil, ErrTradingNotRunning
	}
	if _, err := os.Stat(filepath.Join(mgr.dexDir(), "dexc.db")); errors.Is(err, os.ErrNotExist) {
		if del {
			return nil, mgr.deleteTradingData()
		}
		return nil, nil
	}
	// Trading off, core's data is a turn-on cut short or a deleted trading
	// wallet's, and core runs for the reset alone: started here, or kept by
	// an earlier reset's wait for the BTC and LTC syncs.
	if !on {
		if c == nil {
			// No wallet handed over: the last hand-over may be another
			// wallet's, from a turn-on refused, and core would open its VAR
			// wallet on that wallet's trading account. The check reads core's
			// bonds from its database, not from the VAR wallet.
			mon.SetHostWallet(nil, nil, 0)
			if c, err = mgr.startDEX(); err != nil {
				return nil, err
			}
		}
		defer func() {
			// Kept after a check that passed or a refusal, so the BTC and
			// LTC wallets sync for the reset or the next try; a turn-on
			// stops it before it starts its own. Logged out, so it posts no
			// bond and reads core's orders from its database next time.
			// Kept on a refusal for an order too: core's login sent a blind
			// cancel for each order the server books that core did not load
			// (with trading off, every VAR order), and only a running core
			// answers the server's preimage request for it. Kept on any other
			// error too, a wrong startup passphrase among them: a cancel an
			// earlier check sent may still wait for its preimage. Not once the
			// delete has stopped it, or a start in its place failed.
			mgr.dex.mu.Lock()
			keep := c != nil && mgr.dex.core == c
			mgr.dex.mu.Unlock()
			if keep {
				if lerr := c.Logout(); lerr != nil {
					log.Errorf("Logging the DEX client out: %v", lerr)
					keep = false
				}
				// Logged in until now: a reconnect sends a blind cancel too.
				if loggedIn {
					mgr.dex.resetLogout = time.Now()
					mgr.dex.resetCancelEnd = time.Time{}
					if listed {
						mgr.dex.resetCancelEnd = mgr.dex.resetLogout.Add(2 * longestEpoch(c.Exchanges()))
					}
				}
			}
			if !keep {
				mgr.stopCore(false)
			}
		}()
	}
	// Uninitialized after a VARDEX server out of reach: no credentials, so no
	// account, bond or wallet.
	if c.IsInitialized() {
		appPW := []byte(startupPass)
		blocked := &TradingResetBlockedError{}
		if !on {
			// With no VAR wallet core loads none of its trades, so they are
			// read from its database, which it reads before its login: core
			// started here, or kept logged out.
			if err := storedSwaps(c, blocked); err != nil {
				return nil, err
			}
			// A kept core's login does not send the server a blind cancel
			// again, so one that failed would never be retried: a new core's
			// login sends it. Not inside two epochs of the last logout, while
			// that core may still owe its cancel's preimage: checks closer
			// together than that keep the kept core. Core's database lists the
			// order after the server unbooks it too, so each check past that
			// restarts core until trading is turned on. Not for a wrong
			// passphrase either: the kept core's wallets go on syncing.
			listed = blocked.Booked || len(blocked.NotOpened) > 0
			if kept && listed && time.Since(mgr.dex.resetLogout) >= 2*longestEpoch(c.Exchanges()) &&
				mgr.VerifyStartupPassphrase(startupPass) == nil {
				mgr.stopCore(false)
				mon.SetHostWallet(nil, nil, 0)
				if c, err = mgr.startDEX(); err != nil {
					return nil, err
				}
			}
		}
		if err := c.Login(appPW); err != nil {
			return nil, fmt.Errorf("logging in to the DEX client: %w", err)
		}
		loggedIn = true
		if dust, err = tradingBlockers(c, appPW, true, mgr.dexDir(), blocked, !on); err != nil || !del {
			return dust, err
		}
		// Logout refuses an active order at once and stops bond renewal, so
		// the bonds read again after it stay all there are, but for a bond
		// whose post was under way as renewal was turned off or the account
		// disabled: core's database is read once more after core stops.
		if err := c.Logout(); err != nil {
			blocked := &TradingResetBlockedError{}
			if err := tradingActivity(c, blocked); err != nil {
				return nil, err
			}
			return nil, blocked
		}
		if _, err = tradingBlockers(c, appPW, false, mgr.dexDir(), &TradingResetBlockedError{}, !on); err != nil {
			// Logout locked core's wallets: a swap step or a refund needs
			// them unlocked again.
			if lerr := c.Login(appPW); lerr != nil {
				log.Errorf("Logging in to the DEX client again: %v", lerr)
			} else if lerr := openDEXWallets(c, appPW); lerr != nil {
				log.Errorf("Unlocking the DEX's wallets again: %v", lerr)
			}
			return nil, err
		}
	}
	if !del {
		return dust, nil
	}
	mgr.stopCore(false)
	if resetCoreStopped != nil {
		resetCoreStopped()
	}
	// Core stores a bond before it sends it, and closes its database before
	// its Run returns, which stopCore waits for: a bond post after that fails
	// to store and is not sent. A bond here is one a post under way stored
	// after the read above. Trading, if it was on, starts again, so core
	// refunds it after its lock time, an enabled account's posted first.
	blocked, err := storedBonds(filepath.Join(mgr.dexDir(), "dexc.db"))
	if err == nil && blocked == nil {
		return dust, mgr.deleteTradingData()
	}
	if on {
		if serr := mgr.startTrading(startupPass, nil); serr != nil {
			log.Errorf("Starting trading again after the reset found a bond: %v", serr)
		}
	}
	if err != nil {
		return nil, err
	}
	return nil, blocked
}

// resetCoreStopped, when set, runs as a reset has stopped core, before it
// reads core's database for bonds: a test stores a bond there.
var resetCoreStopped func()

// storedBonds reads the bonds not refunded in core's database, core stopped,
// as tradingBlockers names them, without the server's config.
func storedBonds(dbPath string) (*TradingResetBlockedError, error) {
	d, err := bolt.NewDB(dbPath, dex.Disabled, bolt.Opts{})
	if err != nil {
		return nil, fmt.Errorf("opening the DEX's database: %w", err)
	}
	defer d.(*bolt.BoltDB).Close()
	accts, err := d.Accounts()
	if err != nil {
		return nil, fmt.Errorf("reading the DEX's bonds: %w", err)
	}
	blocked := &TradingResetBlockedError{Disabled: true}
	for _, a := range accts {
		for _, b := range a.Bonds {
			if !b.Refunded {
				blocked.Bonds = append(blocked.Bonds, tradingBond(b))
				blocked.Disabled = blocked.Disabled && a.Disabled
			}
		}
		blocked.Renewal = blocked.Renewal || !a.Disabled && a.TargetTier > 0
	}
	if len(blocked.Bonds) == 0 {
		return nil, nil
	}
	return blocked, nil
}

// tradingOffForBadWallet turns trading off when the trading wallet, which
// failed to load, is deleted from the wallet list. Core's data stays, with
// the swaps and bonds it holds.
func (mgr *AssetsManager) tradingOffForBadWallet(walletID int) error {
	mgr.dex.turnOn.Lock()
	defer mgr.dex.turnOn.Unlock()
	id, on, err := mgr.tradingWallet()
	if err != nil || !on || id != walletID {
		return err
	}
	// Set first: a stop before trading is off leaves it on, which the
	// query reads as not deleted.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletDeletedKey, true); err != nil {
		return fmt.Errorf("marking the trading wallet deleted: %w", err)
	}
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletKey); err != nil && !errors.Is(err, storm.ErrNotFound) {
		return fmt.Errorf("turning trading off: %w", err)
	}
	return nil
}

// deleteTradingData turns trading off, then deletes core's data: a stop
// between the two leaves a turn-on cut short, which a reset deletes.
func (mgr *AssetsManager) deleteTradingData() error {
	// First: a stop after it leaves trading as it was, or off with the data
	// read as a turn-on cut short, which the next reset deletes.
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletDeletedKey); err != nil && !errors.Is(err, storm.ErrNotFound) {
		return fmt.Errorf("clearing the trading wallet's delete: %w", err)
	}
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletKey); err != nil && !errors.Is(err, storm.ErrNotFound) {
		return fmt.Errorf("turning trading off: %w", err)
	}
	for _, key := range []string{tradingDiscoveredKey, tradingAccountXpubKey} {
		if err := mgr.params.DB.Delete(appConfigBucketName, key); err != nil && !errors.Is(err, storm.ErrNotFound) {
			return fmt.Errorf("clearing %s: %w", key, err)
		}
	}
	// Renamed first, so a stop during the removal leaves no part of it in
	// place for the next turn-on; what such a stop left is removed here.
	entries, _ := os.ReadDir(filepath.Dir(mgr.dexDir()))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(mgr.dexDir())+".deleted-") {
			_ = os.RemoveAll(filepath.Join(filepath.Dir(mgr.dexDir()), e.Name()))
		}
	}
	gone := mgr.dexDir() + fmt.Sprintf(".deleted-%d", time.Now().UnixNano())
	if err := os.Rename(mgr.dexDir(), gone); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("deleting the trading data: %w", err)
	}
	return os.RemoveAll(gone)
}

// storedSwaps marks blocked with the active orders core's database holds,
// read logged out: once Logout passed, only orders core did not load are
// left, those of a coin whose wallet it failed to open, named by that coin.
func storedSwaps(c *core.Core, blocked *TradingResetBlockedError) error {
	ords, _, err := c.ActiveOrders()
	if err != nil {
		return fmt.Errorf("reading the DEX's orders: %w", err)
	}
	for _, list := range ords {
		for _, o := range list {
			named := false
			for _, id := range []uint32{o.BaseID, o.QuoteID} {
				if c.WalletState(id) == nil {
					named = true
					blocked.addNotOpened(id)
				}
			}
			blocked.Booked = blocked.Booked || !named
		}
	}
	return nil
}

// longestEpoch is the longest epoch of the markets core holds a config for,
// on the servers it has an account with: a view-only connection places no
// order, so no cancel waits for its epochs.
func longestEpoch(xcs map[string]*core.Exchange) (d time.Duration) {
	for _, xc := range xcs {
		if xc.ViewOnly {
			continue
		}
		for _, m := range xc.Markets {
			d = max(d, time.Duration(m.EpochLen)*time.Millisecond)
		}
	}
	return d
}

func coinSymbol(assetID uint32) string { return strings.ToUpper(dex.BipIDSymbol(assetID)) }

func tradingBond(b *db.Bond) TradingBond {
	return TradingBond{Symbol: coinSymbol(b.AssetID), Atoms: b.Amount, RefundAfter: time.Unix(int64(b.LockTime), 0)}
}

// notOpened is whether core failed to load the wallet (nil) or to connect it:
// StartTrading goes on without a BTC or LTC wallet in either case.
func notOpened(st *core.WalletState) bool { return st == nil || !st.Running }

// walletSynced is whether core's native wallet has synced; a test sets it
// to hold the wait line, which the simnet harness syncs past at once.
var walletSynced = func(st *core.WalletState) bool { return st.Synced }

// sleep waits d, or until quit closes; a test sets it to see a turn-on's
// wait.
var sleep = func(d time.Duration, quit <-chan struct{}) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-quit:
	}
}

// addNotOpened names a coin whose wallet did not open, once.
func (e *TradingResetBlockedError) addNotOpened(assetID uint32) {
	if sym := coinSymbol(assetID); !slices.Contains(e.NotOpened, sym) {
		e.NotOpened = append(e.NotOpened, sym)
	}
}

// tradingActivity marks blocked with core's orders: a match still active, or
// else an order booked or placed. A booked order beside an active match is
// named once the match is done. Core loads an order whose BTC or LTC wallet
// it holds but did not connect: that coin is named too, while core is active.
// Core's active orders, not its markets, which it lists only with the
// server's config.
func tradingActivity(c *core.Core, blocked *TradingResetBlockedError) error {
	if !c.Active() {
		return nil
	}
	orders, _, err := c.ActiveOrders()
	if err != nil {
		return err
	}
	for _, ords := range orders {
		for _, o := range ords {
			for _, m := range o.Matches {
				blocked.Match = blocked.Match || m.Active
			}
			for _, id := range []uint32{o.BaseID, o.QuoteID} {
				if notOpened(c.WalletState(id)) {
					blocked.addNotOpened(id)
				}
			}
		}
	}
	blocked.Booked = !blocked.Match
	return nil
}

// tradingBlockers reads what keeps the trading data from being deleted, and
// the BTC and LTC balances too small to send. Logged in, it reads core's
// orders in memory; logged out, the ones in core's database, which hold the
// swaps of a wallet core failed to load and so left out of memory.
//
// A BTC or LTC wallet core created (its folder is in dexDir) but has not
// opened, or failed to connect, is returned with the dust, unread: the
// confirm says its balance could not be read.
//
// blocked holds what the caller read already. A BTC or LTC wallet not synced
// yet is listed in it as Syncing with listWait (trading off), else refused at
// once with ErrTradingTurningOn.
func tradingBlockers(c *core.Core, appPW []byte, loggedIn bool, dexDir string, blocked *TradingResetBlockedError, listWait bool) (dust []TradingCoin, err error) {
	if loggedIn {
		if err := tradingActivity(c, blocked); err != nil {
			return nil, err
		}
	} else if err := storedSwaps(c, blocked); err != nil {
		return nil, err
	}
	// Every account core holds, not only this build's host: a bond of a
	// host an older build used is lost with the data too.
	enabledBonds := false
	for host, x := range c.Exchanges() {
		// A view-only connection has no account key for the export to read. It
		// can hold bonds of a suspended account its discovery skipped, which
		// core lists only once restarted, and only with the server's config:
		// until then this misses them, and storedBonds refuses the delete.
		bonds := slices.Concat(x.Auth.LiveBonds, x.Auth.ExpiredBonds)
		if !x.ViewOnly {
			var err error
			if _, bonds, err = c.AccountExport(appPW, host); err != nil {
				return nil, fmt.Errorf("reading the DEX's bonds: %w", err)
			}
		}
		held := false // core keeps refunded bonds in the list
		for _, b := range bonds {
			if !b.Refunded {
				held = true
				blocked.Bonds = append(blocked.Bonds, tradingBond(b))
			}
		}
		// Core refunds bonds by the last server config it holds; with none,
		// Exchange lists no bond assets.
		blocked.ServerUnreached = blocked.ServerUnreached || held && !x.Disabled && len(x.BondAssets) == 0
		// Refused so that no bond core posts after resetTrading's read past
		// Logout is deleted unstored. Core reads the tier from the server's
		// config, which it keeps once it has it; until then it posts none.
		blocked.Renewal = blocked.Renewal || !x.Disabled && x.Auth.TargetTier > 0
		enabledBonds = enabledBonds || held && !x.Disabled
	}
	blocked.Disabled = !enabledBonds
	for _, assetID := range nativeWallets {
		st := c.WalletState(assetID)
		if notOpened(st) {
			// Unsure (an error other than not there) counts as there.
			if _, err := os.Stat(filepath.Join(dexDir, "assetdb", dex.BipIDSymbol(assetID))); !errors.Is(err, os.ErrNotExist) {
				dust = append(dust, TradingCoin{Symbol: coinSymbol(assetID), Unread: true})
			}
			continue
		}
		if !walletSynced(st) {
			if !listWait {
				return nil, ErrTradingTurningOn
			}
			blocked.Syncing = true
			continue
		}
		bal, err := c.AssetBalance(assetID)
		if err != nil {
			return nil, fmt.Errorf("reading the DEX's %s balance: %w", dex.BipIDSymbol(assetID), err)
		}
		// Renewal's reserve is in Locked: core sends none of it, and keeps it
		// for a disabled account too, until renewal is turned off.
		blocked.Renewal = blocked.Renewal || bal.BondReserves > 0
		total := bal.Available + bal.Immature + bal.Locked - bal.BondReserves
		if total == 0 {
			continue
		}
		// One send of all of it, the fee taken from it, to no address.
		_, _, err = c.EstimateSendTxFee("", assetID, total, true, true)
		if err != nil && strings.Contains(err.Error(), "output value is dust") {
			dust = append(dust, TradingCoin{Symbol: coinSymbol(assetID), Atoms: total})
		} else {
			blocked.Balances = append(blocked.Balances, TradingCoin{Symbol: coinSymbol(assetID), Atoms: total})
		}
	}
	if blocked.Match || blocked.Booked || len(blocked.Bonds) > 0 || blocked.Renewal || len(blocked.Balances) > 0 || len(blocked.NotOpened) > 0 || blocked.Syncing {
		return nil, blocked
	}
	return dust, nil
}

// TradingDataInUse is whether core holds credentials on this network: trading
// on, or a turn-on cut short after core was initialized. Settings' wipe of the
// network's data is refused then: only a reset checks swaps and bonds first.
func (mgr *AssetsManager) TradingDataInUse() (bool, error) {
	// A turn-on running may initialize core, or be removing its data.
	if !mgr.dex.turnOn.TryLock() {
		return true, nil
	}
	defer mgr.dex.turnOn.Unlock()
	return mgr.coreInitialized()
}

// coreInitialized is whether core holds credentials; the caller holds the
// turn-on lock.
func (mgr *AssetsManager) coreInitialized() (bool, error) {
	var inUse bool
	_, err := mgr.withDEX(func(c *core.Core) error {
		inUse = c.IsInitialized()
		return nil
	})
	return inUse, err
}

// WipeNetworkData removes the network's data and logs, as Settings' wipe
// does, unless a turn-on runs or core holds credentials: only a reset checks
// swaps and bonds first. A refusal, or a failure of the check
// (ErrTradingDataCheck), leaves everything as it was. Otherwise it shuts the
// manager down, so Windows lets the open databases' files go, then removes
// them; any error is then the removal's, or ErrShutDown when a Shutdown
// came first and nothing was removed.
func (mgr *AssetsManager) WipeNetworkData() error {
	if err := mgr.stopForWipe(); err != nil {
		return err
	}
	// Past the lock, the DEX client being stopped for good keeps a turn-on
	// from starting before the shutdown, which waits for one already running.
	// The removal runs as part of the shutdown, so a quit meanwhile, whose
	// Shutdown waits for it, does not exit halfway through it.
	err := ErrShutDown
	mgr.shutdownOnce.Do(func() {
		mgr.shutdown()
		err = mgr.RemoveRootDir()
	})
	return err
}

// stopForWipe checks, under the turn-on lock, that the wipe may go on, and
// stops the DEX client for good.
func (mgr *AssetsManager) stopForWipe() error {
	if !mgr.dex.turnOn.TryLock() {
		return ErrTradingTurningOn
	}
	defer mgr.dex.turnOn.Unlock()
	inUse, err := mgr.coreInitialized()
	if err != nil {
		// %v: the check's own file errors must not read as the removal's.
		return fmt.Errorf("%w: %v", ErrTradingDataCheck, err)
	}
	if inUse {
		return ErrTradingDataExists
	}
	mgr.stopDEX()
	return nil
}

// resetForDelete resets the trading data before the trading wallet is
// deleted, after checking its spending passphrase: a wrong one must leave the
// trading data as it was. Another wallet needs nothing.
func (mgr *AssetsManager) resetForDelete(walletID int, privPass, startupPass string) error {
	// A turn-on marks its wallet only as it ends: until then any delete waits.
	if !mgr.dex.turnOn.TryLock() {
		return ErrTradingTurningOn
	}
	mgr.dex.turnOn.Unlock()
	id, on, err := mgr.tradingWallet()
	if err != nil {
		return err
	}
	if !on || id != walletID {
		return nil
	}
	w, ok := mgr.WalletWithID(walletID).(*dcr.Asset)
	if !ok {
		return errors.New(utils.ErrNotExist)
	}
	// The delete's own check, which takes the passphrase untrimmed: one it
	// refuses must not get past this one.
	if err := w.Wallet.UnlockWallet(privPass); err != nil {
		return err
	}
	w.Wallet.LockWallet()
	return mgr.ResetTrading(startupPass)
}
