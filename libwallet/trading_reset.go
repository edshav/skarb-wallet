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

	"decred.org/dcrdex/client/core"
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
// It is refused while a turn-on runs or core's BTC or LTC wallet has not
// synced (ErrTradingTurningOn), after a start that went on without trading
// (ErrTradingNotRunning: no login, so no bond check), with a startup
// passphrase core's login refuses, and while core has an order or a match
// active, a bond not refunded, bond renewal on, or a BTC or LTC balance it
// can send (*TradingResetBlockedError), and, read logged out from core's database, an
// active order of a coin whose wallet core did not open. A balance too small
// to send is returned as dust, and a BTC or LTC wallet core created but did
// not open is returned unread; both are deleted with the rest.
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
	if on && c == nil {
		return nil, ErrTradingNotRunning
	}
	if _, err := os.Stat(filepath.Join(mgr.dexDir(), "dexc.db")); errors.Is(err, os.ErrNotExist) {
		if del {
			return nil, mgr.deleteTradingData()
		}
		return nil, nil
	}
	if c == nil { // a turn-on cut short: core's data without trading on
		if c, err = mgr.startDEX(); err != nil {
			return nil, err
		}
		defer func() {
			if !del || err != nil {
				mgr.stopCore(false)
			}
		}()
	}
	// Uninitialized after a VARDEX server out of reach: no credentials, so no
	// account, bond or wallet.
	if c.IsInitialized() {
		appPW := []byte(startupPass)
		if err := c.Login(appPW); err != nil {
			return nil, fmt.Errorf("logging in to the DEX client: %w", err)
		}
		if dust, err = tradingBlockers(c, appPW, true, mgr.dexDir()); err != nil || !del {
			return dust, err
		}
		// Logout refuses an active order at once and stops bond renewal, so
		// the bonds read again after it stay all there are. Renewal on was
		// refused above; only a bond whose post was under way as renewal was
		// turned off, or the account disabled, may still be stored after the
		// read.
		if err := c.Logout(); err != nil {
			blocked := &TradingResetBlockedError{}
			tradingActivity(c, blocked)
			return nil, blocked
		}
		if _, err = tradingBlockers(c, appPW, false, mgr.dexDir()); err != nil {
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
	return dust, mgr.deleteTradingData()
}

// deleteTradingData turns trading off, then deletes core's data: a stop
// between the two leaves a turn-on cut short, which a reset deletes.
func (mgr *AssetsManager) deleteTradingData() error {
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletKey); err != nil && !errors.Is(err, storm.ErrNotFound) {
		return fmt.Errorf("turning trading off: %w", err)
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
					if sym := coinSymbol(id); !slices.Contains(blocked.NotOpened, sym) {
						blocked.NotOpened = append(blocked.NotOpened, sym)
					}
				}
			}
			blocked.Booked = blocked.Booked || !named
		}
	}
	return nil
}

func coinSymbol(assetID uint32) string { return strings.ToUpper(dex.BipIDSymbol(assetID)) }

// tradingActivity marks blocked with core's orders: a match still active, or
// else an order booked or placed. A booked order beside an active match is
// named once the match is done.
func tradingActivity(c *core.Core, blocked *TradingResetBlockedError) {
	if !c.Active() {
		return
	}
	for _, x := range c.Exchanges() {
		for _, mkt := range x.Markets {
			for _, o := range mkt.Orders {
				for _, m := range o.Matches {
					blocked.Match = blocked.Match || m.Active
				}
			}
		}
	}
	blocked.Booked = !blocked.Match
}

// tradingBlockers reads what keeps the trading data from being deleted, and
// the BTC and LTC balances too small to send. Logged in, it reads core's
// orders in memory; logged out, the ones in core's database, which hold the
// swaps of a wallet core failed to load and so left out of memory.
//
// A BTC or LTC wallet core created (its folder is in dexDir) but has not
// opened is returned with the dust, unread: the confirm says its balance
// could not be read.
func tradingBlockers(c *core.Core, appPW []byte, loggedIn bool, dexDir string) (dust []TradingCoin, err error) {
	blocked := &TradingResetBlockedError{}
	if loggedIn {
		tradingActivity(c, blocked)
	} else if err := storedSwaps(c, blocked); err != nil {
		return nil, err
	}
	// Every account core holds, not only this build's host: a bond of a
	// host an older build used is lost with the data too.
	enabledBonds := false
	for host, x := range c.Exchanges() {
		_, bonds, err := c.AccountExport(appPW, host)
		if err != nil {
			return nil, fmt.Errorf("reading the DEX's bonds: %w", err)
		}
		held := false // core keeps refunded bonds in the list
		for _, b := range bonds {
			if !b.Refunded {
				held = true
				blocked.Bonds = append(blocked.Bonds, TradingBond{Symbol: coinSymbol(b.AssetID), Atoms: b.Amount, RefundAfter: time.Unix(int64(b.LockTime), 0)})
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
		if st == nil {
			// Unsure (an error other than not there) counts as there.
			if _, err := os.Stat(filepath.Join(dexDir, "assetdb", dex.BipIDSymbol(assetID))); !errors.Is(err, os.ErrNotExist) {
				dust = append(dust, TradingCoin{Symbol: coinSymbol(assetID), Unread: true})
			}
			continue
		}
		if !st.Synced {
			return nil, ErrTradingTurningOn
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
	if blocked.Match || blocked.Booked || len(blocked.Bonds) > 0 || blocked.Renewal || len(blocked.Balances) > 0 || len(blocked.NotOpened) > 0 {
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
	var inUse bool
	_, err := mgr.withDEX(func(c *core.Core) error {
		inUse = c.IsInitialized()
		return nil
	})
	return inUse, err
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
