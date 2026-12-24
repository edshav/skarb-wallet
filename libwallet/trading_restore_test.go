//go:build !android && !ios

package libwallet

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/server/account"
	"github.com/asdine/storm"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestWaitSyncs: the wait reports each wallet core holds and runs, skips a
// BTC or LTC wallet held but not running and one core does not hold, returns
// once every reported wallet has synced, VAR's included, and ends when core
// stops.
func TestWaitSyncs(t *testing.T) {
	states := map[uint32]*core.WalletState{
		mon.BipID: {Running: true, SyncProgress: 0.5},
		btc.BipID: {Running: true, SyncProgress: 0.2},
		ltc.BipID: {Running: false}, // held, did not connect
	}
	synced := &core.WalletState{Running: true, SyncProgress: 1, Synced: true}
	polls := 0                  // counted at BTC's read, after VAR's in each poll
	quit := make(chan struct{}) // a wait past its fifth poll fails the test
	state := func(id uint32) *core.WalletState {
		if id == btc.BipID {
			polls++
			if polls == 5 {
				close(quit)
			}
			if polls == 2 { // BTC synced at the second poll, VAR at the third
				states[btc.BipID] = synced
			}
		}
		if id == mon.BipID && polls == 2 {
			states[mon.BipID] = synced
		}
		return states[id]
	}
	var reports []TradingProgress
	if err := waitSyncs(state, func(p TradingProgress) { reports = append(reports, p) }, quit, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 3 {
		t.Fatalf("%d reports, want 3: %+v", len(reports), reports)
	}
	first, last := reports[0], reports[2]
	want := []WalletSync{{Symbol: "VAR", Progress: 0.5}, {Symbol: "BTC", Progress: 0.2}}
	if first.Stage != TradingStageSync || len(first.Syncs) != 2 || first.Syncs[0] != want[0] || first.Syncs[1] != want[1] {
		t.Errorf("first report %+v, want the sync stage with %+v", first, want)
	}
	if len(last.Syncs) != 2 || !last.Syncs[0].Synced || !last.Syncs[1].Synced {
		t.Errorf("last report %+v, want both synced", last)
	}

	// No progress callback, as a resume at start passes, and a BTC wallet
	// core does not hold.
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a wait with no callback and no BTC wallet: %v", r)
			}
		}()
		noBTC := func(id uint32) *core.WalletState {
			if id == btc.BipID {
				return nil
			}
			return synced
		}
		if err := waitSyncs(noBTC, nil, make(chan struct{}), time.Millisecond); err != nil {
			t.Error(err)
		}
	}()

	// Never synced: core's stop ends the wait.
	quit = make(chan struct{})
	close(quit)
	never := func(id uint32) *core.WalletState { return &core.WalletState{Running: true} }
	done := make(chan error, 1)
	go func() { done <- waitSyncs(never, func(TradingProgress) {}, quit, time.Hour) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a wait for wallets never synced returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait went on past core's stop")
	}
}

// TestBondAssetToRenew: renewal goes on in the asset of the unrefunded bond
// with the latest lock time; with none, there is none. BTC's asset ID is 0.
func TestBondAssetToRenew(t *testing.T) {
	bonds := []*db.Bond{
		{AssetID: mon.BipID, LockTime: 100},
		{AssetID: btc.BipID, LockTime: 300},
		{AssetID: ltc.BipID, LockTime: 400, Refunded: true},
		{AssetID: ltc.BipID, LockTime: 200},
		{AssetID: account.PrepaidBondID, LockTime: 500},               // no coin to renew in
		{AssetID: ltc.BipID, LockTime: 600, KeyIndex: math.MaxUint32}, // a bond core found no key of: not this account's
	}
	if id, ok := bondAssetToRenew(bonds); !ok || id != btc.BipID {
		t.Errorf("bond asset %d, %v; want BTC's", id, ok)
	}
	if _, ok := bondAssetToRenew([]*db.Bond{{AssetID: mon.BipID, Refunded: true}}); ok {
		t.Error("an asset from refunded bonds alone")
	}
}

// renewals is a bondRenewer holding bonds; it keeps the forms it is sent.
type renewals struct {
	bonds []*db.Bond
	forms []*core.BondOptionsForm
}

func (r *renewals) UpdateBondOptions(form *core.BondOptionsForm) error {
	r.forms = append(r.forms, form)
	return nil
}

// finder is core for discover: the server is out of reach for the first
// outOfReach adds of the view-only record, then back.
type finder struct {
	renewals
	outOfReach, adds, tries int
	record, found           bool
	early                   int // discoveries run with no record
}

func (f *finder) WalletState(uint32) *core.WalletState {
	return &core.WalletState{Running: true, Synced: true}
}

func (f *finder) Exchange(string) (*core.Exchange, error) {
	if !f.record {
		return nil, errors.New("unknown DEX")
	}
	return &core.Exchange{ViewOnly: true}, nil
}

func (f *finder) AddDEX([]byte, string, any) error {
	if f.adds++; f.adds <= f.outOfReach {
		return errors.New("server out of reach")
	}
	f.record = true
	return nil
}

func (f *finder) DiscoverAccount(string, []byte, any) (*core.Exchange, bool, error) {
	f.tries++
	if !f.record {
		f.early++
		return nil, false, errors.New("server out of reach")
	}
	// The found account's bonds; core's database may hold a skipped key's too.
	return &core.Exchange{Auth: core.ExchangeAuth{LiveBonds: f.bonds}}, f.found, nil
}

// TestDiscoverWaitsForRecord: with the server out of reach, discovery adds
// the view-only record again before each try and runs only once core holds
// it, once the server is back: on a connection of its own, discovery would
// drop a suspended account's bond the record keeps.
func TestDiscoverWaitsForRecord(t *testing.T) {
	retry := discoverRetry
	discoverRetry = time.Millisecond
	t.Cleanup(func() { discoverRetry = retry })
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	for _, found := range []bool{false, true} {
		f := &finder{outOfReach: 3, found: found, renewals: renewals{bonds: []*db.Bond{{AssetID: ltc.BipID, LockTime: 100}}}}
		if err := mgr.params.DB.Delete(appConfigBucketName, tradingDiscoveredKey); err != nil && !errors.Is(err, storm.ErrNotFound) {
			t.Fatal(err)
		}
		// No core runs, so a loop that never adds the record would not end.
		done := make(chan error, 1)
		go func() { done <- mgr.discover(f, nil, nil) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("found %v: discovery still retrying after 10s: %d adds, %d discoveries", found, f.adds, f.tries)
		}
		if f.early != 0 || f.adds != 4 || f.tries != 1 {
			t.Errorf("found %v, server out of reach for 3 adds, then back: %d adds, %d discoveries, %d with no record; want 4, 1, 0", found, f.adds, f.tries, f.early)
		}
		// The record the loop added is view-only: an account found on it gets
		// renewal on.
		if found != (len(f.forms) == 1) || found && *f.forms[0].BondAssetID != ltc.BipID {
			t.Errorf("found %v: renewal set %d times, want once in LTC, the found account's bond coin", found, len(f.forms))
		}
		var discovered bool
		if err := mgr.params.DB.Get(appConfigBucketName, tradingDiscoveredKey, &discovered); err != nil || !discovered {
			t.Errorf("found %v: discovery's return: %v, %v; want it stored", found, discovered, err)
		}
	}
}

// TestRenewalOn: renewal goes on, at tier 1, in the asset of the account's
// bond; an account bonded only by a prepaid bond, or only by bonds of no key
// of the seed, gets none, as discovery leaves the bond asset BTC's.
func TestRenewalOn(t *testing.T) {
	r := &renewals{bonds: []*db.Bond{{AssetID: ltc.BipID, LockTime: 100}}}
	renewalOn(r, r.bonds, "host")
	if len(r.forms) != 1 || *r.forms[0].BondAssetID != ltc.BipID || *r.forms[0].TargetTier != 1 || r.forms[0].Host != "host" {
		t.Errorf("renewal for an LTC bond: %+v", r.forms)
	}
	r = &renewals{bonds: []*db.Bond{{AssetID: mon.BipID, LockTime: 100}, {AssetID: account.PrepaidBondID, LockTime: 200}}}
	renewalOn(r, r.bonds, "host")
	if len(r.forms) != 1 || *r.forms[0].BondAssetID != mon.BipID || *r.forms[0].TargetTier != 1 {
		t.Errorf("renewal for a VAR bond and a later prepaid one: %+v", r.forms)
	}
	for what, bonds := range map[string][]*db.Bond{
		"prepaid only": {{AssetID: account.PrepaidBondID, LockTime: 100}},
		"keyless only": {{AssetID: ltc.BipID, LockTime: 100, KeyIndex: math.MaxUint32}},
	} {
		r := &renewals{bonds: bonds}
		renewalOn(r, r.bonds, "host")
		if len(r.forms) != 0 {
			t.Errorf("%s: renewal turned on: tier %d in %d", what, *r.forms[0].TargetTier, *r.forms[0].BondAssetID)
		}
	}
}

// TestKeptTradingAccount: with core's data kept from a trading wallet since
// deleted, a wallet restored from its seed takes the account core's data
// used, renamed Trading, not a new one; a wallet of another seed, and a
// restored wallet that lacks the account, are left as they are.
func TestKeptTradingAccount(t *testing.T) {
	const spend = "spend pass"
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	newWallet := func(name string, extra int) *dcr.Asset {
		a, err := mgr.CreateNewDCRWallet(name, spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
		if err != nil {
			t.Fatal(err)
		}
		w := a.(*dcr.Asset)
		for i := 0; i < extra; i++ {
			if _, err := w.CreateNewAccount(fmt.Sprintf("extra %d", i), spend); err != nil {
				t.Fatal(err)
			}
		}
		return w
	}
	old := newWallet("old", 1) // Savings at 1, so trading at 2
	acct, err := tradingAccount(old, spend)
	if err != nil {
		t.Fatal(err)
	}
	if acct != 2 {
		t.Fatalf("old trading account %d, want 2", acct)
	}
	if err := mgr.keepTradingAccount(old, acct); err != nil {
		t.Fatal(err)
	}
	// The record outlives the wallet's delete, so it holds no key that
	// derives the accounts' addresses.
	var stored keptAccount
	if err := mgr.params.DB.Get(appConfigBucketName, tradingAccountXpubKey, &stored); err != nil {
		t.Fatal(err)
	}
	for _, n := range []uint32{0, acct} {
		xpub, err := old.Internal().DCR.AccountXpub(context.Background(), n)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Xpub == xpub.String() || stored.Default == xpub.String() {
			t.Errorf("the stored record holds account %d's extended public key", n)
		}
	}
	seed, err := old.DecryptSeed(spend)
	if err != nil {
		t.Fatal(err)
	}
	restore := func(name string, accounts int) *dcr.Asset {
		a, err := mgr.RestoreDCRWallet(name, seed, spend, sharedW.WordSeed33, sharedW.PassphraseTypePass)
		if err != nil {
			t.Fatal(err)
		}
		w := a.(*dcr.Asset)
		// As the restore's sync discovers them, by their default names.
		for i := 1; i <= accounts; i++ {
			if _, err := w.CreateNewAccount(fmt.Sprintf("account-%d", i), spend); err != nil {
				t.Fatal(err)
			}
		}
		return w
	}
	ctx := context.Background()

	r := restore("restored", 2)
	if err := mgr.keptTradingAccount(r, spend); err != nil {
		t.Fatal(err)
	}
	if got := r.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != 2 {
		t.Errorf("restored wallet's trading account %d, want 2", got)
	}
	if name, _ := r.Internal().DCR.AccountName(ctx, 2); name != tradingAccountName {
		t.Errorf("restored wallet's account 2 named %q, want %q", name, tradingAccountName)
	}
	// A wallet with a trading account keeps it.
	r.SetInt32ConfigValueForKey(tradingAccountKey, 1)
	if err := mgr.keptTradingAccount(r, spend); err != nil {
		t.Fatal(err)
	}
	if got := r.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != 1 {
		t.Errorf("a wallet trading in account 1 moved to %d", got)
	}

	other := newWallet("other", 0)
	if err := mgr.keptTradingAccount(other, spend); err != nil {
		t.Fatal(err)
	}
	if got := other.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != -1 {
		t.Errorf("another seed's wallet got trading account %d, want none", got)
	}
	if _, err := other.Internal().DCR.AccountName(ctx, 1); err == nil {
		t.Error("another seed's wallet got an account made")
	}

	// A restore whose sync ran locked has discovered no account: the
	// accounts up to the trading account are made.
	short := restore("synced locked", 0)
	if err := mgr.keptTradingAccount(short, spend); err != nil {
		t.Fatal(err)
	}
	if got := short.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != 2 {
		t.Errorf("a restored wallet without the account got trading account %d, want 2", got)
	}
	if name, _ := short.Internal().DCR.AccountName(ctx, 2); name != tradingAccountName {
		t.Errorf("made account 2 named %q, want %q", name, tradingAccountName)
	}
	if name, _ := short.Internal().DCR.AccountName(ctx, 1); name != "account-1" {
		t.Errorf("made account 1 named %q, want account-1", name)
	}
	if _, err := short.Internal().DCR.AccountName(ctx, 3); err == nil {
		t.Error("an account past the trading account made")
	}
	if !short.Internal().DCR.Locked() {
		t.Error("the wallet left unlocked after the accounts were made")
	}

	// A record naming another account of the seed, by its number, is
	// refused: the account's own key does not match.
	stored.Number = 1
	if err := mgr.params.DB.Set(appConfigBucketName, tradingAccountXpubKey, stored); err != nil {
		t.Fatal(err)
	}
	if err := mgr.keptTradingAccount(restore("number changed", 2), spend); err == nil {
		t.Error("a kept account whose number names another account taken")
	}
	stored.Number = acct
	if err := mgr.params.DB.Set(appConfigBucketName, tradingAccountXpubKey, stored); err != nil {
		t.Fatal(err)
	}

	// The trading data's delete forgets the account and the discovery: a
	// restore after it gets a new account, and a start resumes no discovery.
	if err := mgr.params.DB.Set(appConfigBucketName, tradingDiscoveredKey, true); err != nil {
		t.Fatal(err)
	}
	if err := mgr.deleteTradingData(); err != nil {
		t.Fatal(err)
	}
	var discovered bool
	if err := mgr.params.DB.Get(appConfigBucketName, tradingDiscoveredKey, &discovered); !errors.Is(err, storm.ErrNotFound) {
		t.Errorf("the discovery marker after the trading data's delete: %v, %v", discovered, err)
	}
	again := restore("after the reset", 2)
	if err := mgr.keptTradingAccount(again, spend); err != nil {
		t.Fatal(err)
	}
	if got := again.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != -1 {
		t.Errorf("a restore after the trading data's delete got trading account %d, want none", got)
	}
}

// TestPassChangeDuringTurnOn: a turn-on, whose discovery may wait for the
// syncs as long as core runs, refuses a spending passphrase change at once;
// the passphrase stays, and the change works after the turn-on.
func TestPassChangeDuringTurnOn(t *testing.T) {
	const spend = "spending pass"
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	change := func() error {
		return mgr.ChangeSpendingPassphrase(a.GetWalletID(), spend, "new pass", "", sharedW.PassphraseTypePass)
	}
	mgr.dex.turnOn.Lock()
	done := make(chan error, 1)
	go func() { done <- change() }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		err = errors.New("still waiting for the turn-on")
	}
	mgr.dex.turnOn.Unlock()
	if !errors.Is(err, ErrTradingTurningOn) {
		t.Fatalf("a change during a turn-on: %v, want ErrTradingTurningOn", err)
	}
	if err := a.UnlockWallet(spend); err != nil {
		t.Fatalf("the refused change left another passphrase: %v", err)
	}
	a.LockWallet()
	if err := change(); err != nil {
		t.Fatalf("a change after the turn-on: %v", err)
	}
}
