package dcr

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/asdine/storm"
	"github.com/jrick/bitset"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	w "github.com/monetarium/monetarium-wallet/wallet"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// newTestAsset creates a simnet wallet with no network, on a wallets database
// of its own, which it returns too.
func newTestAsset(t *testing.T, pass string) (*Asset, *storm.DB) {
	t.Helper()
	dir := t.TempDir()
	db, err := storm.Open(filepath.Join(dir, "wallets.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Init(&sharedW.Wallet{}); err != nil {
		t.Fatal(err)
	}
	a, err := CreateNewWallet(&sharedW.AuthInfo{
		Name:            "w",
		PrivatePass:     pass,
		PrivatePassType: sharedW.PassphraseTypePass,
		WordSeedType:    sharedW.WordSeed33,
	}, &sharedW.InitParams{RootDir: dir, NetType: utils.Simulation, DB: db, DbDriver: "bdb"})
	if err != nil {
		t.Fatal(err)
	}
	asset := a.(*Asset)
	t.Cleanup(func() { asset.Shutdown(); db.Close() })
	return asset, db
}

// syncRunning sets SpvSync's state with the syncer running; its cancel closes
// the channel, as syncer.Run returning does (once: the cleanup cancels again).
func syncRunning(asset *Asset) {
	canceled := make(chan struct{})
	asset.syncData.mu.Lock()
	asset.syncData.syncing = true
	asset.syncData.syncCanceled = canceled
	asset.syncData.cancelSync = sync.OnceFunc(func() { close(canceled) })
	asset.syncData.mu.Unlock()
}

// pinTxListeners starts n transaction listeners, as a sync starts one once it
// is synced, and gives them a transaction paying the wallet. Each takes
// notificationListenersMu to notify, right after it saves the tx: held here,
// they stop there with the tx's batch in hand until release.
func pinTxListeners(t *testing.T, asset *Asset, n int) (release func()) {
	t.Helper()
	for range n {
		asset.listenForTransactions()
	}
	asset.notificationListenersMu.Lock()
	var once sync.Once
	release = func() { once.Do(asset.notificationListenersMu.Unlock) }
	t.Cleanup(release) // before the wallet's shutdown: cleanups run last first

	ctx := context.Background()
	dcrw := asset.Internal().DCR
	addr, err := dcrw.NewExternalAddress(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, script := addr.PaymentScript()
	tx := wire.NewMsgTx()
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}}, 2e8, nil))
	tx.AddTxOut(wire.NewTxOut(1e8, script))
	if err := dcrw.AddTransaction(ctx, tx, nil); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var row sharedW.Transaction
		if asset.GetWalletDataDb().FindOne("Hash", tx.TxHash().String(), &row) == nil {
			return release
		}
		if time.Now().After(deadline) {
			t.Fatal("the listener did not save the tx")
		}
	}
}

// cancelSync runs CancelSync in the background; the channel closes when it
// returns.
func cancelSync(asset *Asset) <-chan struct{} {
	returned := make(chan struct{})
	go func() {
		asset.CancelSync()
		close(returned)
	}()
	return returned
}

// TestCancelSyncWaitsForTxListener checks that CancelSync returns only after
// the transaction listener of the sync has: a shutdown unloads the wallet
// right after it, under a listener still reading it. The sync is canceled,
// or has ended on its own and left its listener running.
func TestCancelSyncWaitsForTxListener(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
	}{{"canceled", true}, {"ended on its own", false}} {
		t.Run(tc.name, func(t *testing.T) {
			asset, _ := newTestAsset(t, "pass")
			syncRunning(asset)
			release := pinTxListeners(t, asset, 1)
			if !tc.running {
				// syncer.Run returned: its channel closed, then resetSyncData.
				asset.syncData.mu.Lock()
				asset.syncData.cancelSync()
				asset.syncData.cancelSync = nil
				asset.syncData.syncCanceled = nil
				asset.syncData.syncing = false
				asset.syncData.mu.Unlock()
			}
			returned := cancelSync(asset)
			select {
			case <-returned:
				t.Fatal("CancelSync returned while the sync's tx listener was still running")
			case <-time.After(time.Second):
			}
			release()
			select {
			case <-returned:
			case <-time.After(5 * time.Second): // under the 10-second give-up in waitTxListeners
				t.Fatal("CancelSync did not return after the listener did")
			}
		})
	}
}

// TestCancelSyncGivesUp checks the wait's bound with two listeners, a sync's
// and one left by the sync before it, both busy past it: CancelSync
// waits, then gives up on both at once, and a second cancel does not wait for
// them again.
func TestCancelSyncGivesUp(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncRunning(asset)
	pinTxListeners(t, asset, 2)
	returned := cancelSync(asset)
	select {
	case <-returned:
		t.Fatal("CancelSync returned while the sync's tx listeners were still running")
	case <-time.After(time.Second):
	}
	select {
	case <-returned:
	case <-time.After(12 * time.Second): // the 10-second give-up, and a margin
		t.Fatal("CancelSync still waiting on busy listeners past the give-up")
	}
	select {
	case <-cancelSync(asset):
	case <-time.After(time.Second):
		t.Fatal("a second CancelSync waited again for the listeners the first gave up on")
	}
}

// TestShutdownCancelsEveryContext: a wallet's shutdown cancels every context
// asked for from other goroutines, and one asked for after it.
func TestShutdownCancelsEveryContext(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	const callers, each = 8, 1000
	ctxs := make([][]context.Context, callers)
	var started, done sync.WaitGroup
	started.Add(callers)
	for i := range callers {
		done.Go(func() {
			for n := range each {
				ctx, _ := asset.ShutdownContextWithCancel()
				ctxs[i] = append(ctxs[i], ctx)
				if n == 0 {
					started.Done()
				}
			}
		})
	}
	started.Wait()
	asset.Shutdown()
	done.Wait()
	late, _ := asset.ShutdownContextWithCancel()
	if late.Err() == nil {
		t.Error("a context asked for after the shutdown is not canceled")
	}
	live := 0
	for _, list := range ctxs {
		for _, ctx := range list {
			if ctx.Err() == nil {
				live++
			}
		}
	}
	if live > 0 {
		t.Errorf("%d of %d contexts not canceled by the shutdown", live, callers*each)
	}
}

// TestShutdownContextsApart: neither a context's own cancel nor another
// wallet's shutdown ends the wallet's other contexts.
func TestShutdownContextsApart(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	other, _ := newTestAsset(t, "pass")
	kept, _ := asset.ShutdownContextWithCancel()
	ended, cancel := asset.ShutdownContextWithCancel()
	cancel()
	if ended.Err() == nil {
		t.Error("a context's own cancel does not cancel it")
	}
	other.Shutdown()
	if kept.Err() != nil {
		t.Error("a context is canceled with its wallet still running")
	}
}

// startSync starts a real SPV sync, on simnet with no peers.
func startSync(t *testing.T, asset *Asset) {
	t.Helper()
	if err := asset.SpvSync(); err != nil {
		t.Fatal(err)
	}
}

// restartSync runs RestartSpvSync, which must start a new sync within 10
// seconds.
func restartSync(t *testing.T, asset *Asset) {
	t.Helper()
	restarted := make(chan error, 1)
	go func() { restarted <- asset.RestartSpvSync() }()
	select {
	case err := <-restarted:
		if err != nil {
			t.Fatalf("restart refused: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the restart still waits for the sync to end")
	}
}

// waitClosed waits for c, for up to 30 seconds.
func waitClosed(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitFor polls until ok, for up to 10 seconds.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestCancelSyncOfEndingSync: CancelSync returns when the sync ends, and its
// state is cleared, right after the cancel, before CancelSync waits.
func TestCancelSyncOfEndingSync(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	startSync(t, asset)
	asset.syncData.mu.Lock()
	cancel := asset.syncData.cancelSync
	asset.syncData.cancelSync = func() {
		cancel()
		for asset.IsSyncing() {
			time.Sleep(time.Millisecond)
		}
	}
	asset.syncData.mu.Unlock()
	select {
	case <-cancelSync(asset):
	case <-time.After(10 * time.Second):
		t.Fatal("CancelSync still waiting for a sync that has ended")
	}
}

// TestRestartSpvSync: a restart is never refused because the sync it canceled
// has not cleared its state yet.
func TestRestartSpvSync(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	startSync(t, asset)
	for range 50 {
		restartSync(t, asset)
	}
}

// TestRestartUndiscovered: a restart during a restored wallet's first sync
// leaves sync off. A sync of the wallet, locked by then, would find no accounts.
func TestRestartUndiscovered(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	asset.HasDiscoveredAccounts = false
	if err := asset.UnlockWallet("pass"); err != nil {
		t.Fatal(err)
	}
	startSync(t, asset)
	if err := asset.RestartSpvSync(); err == nil {
		t.Error("a locked wallet with accounts to discover was synced again")
	}
	if asset.IsConnectedToDecredNetwork() {
		t.Error("sync is on after a refused restart")
	}
	// Unlocked again and with no sync to end, it can discover them.
	if err := asset.UnlockWallet("pass"); err != nil {
		t.Fatal(err)
	}
	restartSync(t, asset)
}

// TestSpvSyncOnce: of two SpvSync calls at once, one starts a sync and the
// other is refused.
func TestSpvSyncOnce(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	for range 20 {
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- asset.SpvSync() }()
		}
		started := 0
		for range 2 {
			if <-errs == nil {
				started++
			}
		}
		if started != 1 {
			t.Fatalf("%d of 2 syncs started, want 1", started)
		}
		asset.syncData.mu.RLock()
		if asset.syncData.activeSyncData.syncer == nil {
			t.Error("the refused call replaced the running sync's data")
		}
		asset.syncData.mu.RUnlock()
		asset.CancelSync()
		waitFor(t, "the sync to end", func() bool { return !asset.IsSyncing() })
	}
}

// discoverySync sets the state of a sync about to discover addresses.
func discoverySync(asset *Asset) {
	syncRunning(asset)
	asset.syncData.mu.Lock()
	asset.syncData.activeSyncData = &activeSyncData{}
	asset.syncData.mu.Unlock()
}

// TestDiscoveryStartsOnce: a discovery's progress starts only with a sync
// running, and only once.
func TestDiscoveryStartsOnce(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	discoverySync(asset)
	started := func(syncing bool) chan bool {
		asset.syncData.mu.Lock()
		asset.syncData.syncing = syncing
		asset.syncData.mu.Unlock()
		asset.discoverAddressesStarted()
		asset.syncData.mu.RLock()
		defer asset.syncData.mu.RUnlock()
		return asset.syncData.activeSyncData.addressDiscoveryCompletedOrCanceled
	}
	if started(false) != nil {
		t.Error("a discovery's progress started with no sync running")
	}
	if first := started(true); first == nil || started(true) != first {
		t.Error("a discovery's progress did not start, or started twice")
	}
}

// TestDiscoveryProgressStops: no progress is reported for a discovery that has
// been stopped, however soon after its start, and it is for one left running.
func TestDiscoveryProgressStops(t *testing.T) {
	t.Parallel()
	asset, _ := newTestAsset(t, "pass")
	discoverySync(asset)
	reports := make(chan struct{}, 100)
	if err := asset.AddSyncProgressListener(&sharedW.SyncProgressListener{
		OnAddressDiscoveryProgress: func(*sharedW.AddressDiscoveryProgressReport) { reports <- struct{}{} },
	}, "test"); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		asset.discoverAddressesStarted()
		asset.stopUpdatingAddressDiscoveryProgress()
		asset.syncData.mu.Lock()
		asset.syncData.activeSyncData.scanStartTime = time.Time{} // lets the next one start
		asset.syncData.mu.Unlock()
	}
	select {
	case <-reports:
		t.Fatal("progress reported for a stopped discovery")
	case <-time.After(6 * time.Second): // the progress ticks every 5
	}
	asset.discoverAddressesStarted()
	waitClosed(t, reports, "a running discovery's progress")
	asset.stopUpdatingAddressDiscoveryProgress()
}

// TestDiscoveryProgressOwnData: a discovery's progress works on its own data,
// with its sync gone and with a later one running.
func TestDiscoveryProgressOwnData(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncRunning(asset)
	stopped := make(chan bool)
	close(stopped)
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("progress of a discovery whose sync is gone: %v", r)
				asset.syncData.mu.Unlock() // the panic left it locked
			}
		}()
		asset.updateAddressDiscoveryProgress(&activeSyncData{}, stopped)
	}()
	later := &activeSyncData{totalInactiveDuration: time.Minute}
	asset.syncData.mu.Lock()
	asset.syncData.activeSyncData = later
	asset.syncData.mu.Unlock()
	asset.updateAddressDiscoveryProgress(&activeSyncData{}, stopped)
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	if !later.scanStartTime.IsZero() || later.totalInactiveDuration != time.Minute {
		t.Error("an old discovery's progress changed a later sync's data")
	}
}

// TestDiscoveryProgressSyncEnds: the sync may end while a progress report is
// on its way to the listeners.
func TestDiscoveryProgressSyncEnds(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	discoverySync(asset)
	if err := asset.AddSyncProgressListener(&sharedW.SyncProgressListener{
		OnAddressDiscoveryProgress: func(*sharedW.AddressDiscoveryProgressReport) { asset.resetSyncData() },
	}, "test"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("a report on its way when the sync ended: %v", r)
			asset.syncData.mu.Unlock() // the panic left it locked
		}
	}()
	asset.publishAddressDiscoveryProgress(&sharedW.AddressDiscoveryProgressReport{
		GeneralSyncProgress: &sharedW.GeneralSyncProgress{},
	})
}

// TestSyncLost: a synced wallet that loses its sync starts no second tx
// listener and no index pass, and its listeners are told.
func TestSyncLost(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncRunning(asset)
	completed, lost := make(chan struct{}, 1), make(chan struct{}, 1)
	if err := asset.AddSyncProgressListener(&sharedW.SyncProgressListener{
		OnSyncCompleted: func() { completed <- struct{}{} },
		OnSyncCanceled:  func(bool) { lost <- struct{}{} },
	}, "test"); err != nil {
		t.Fatal(err)
	}
	asset.syncedWallet(true)
	waitClosed(t, completed, "the sync to complete")
	if !asset.Synced() {
		t.Error("a synced wallet does not read as synced")
	}
	asset.dbMutex.Lock() // an index pass waits here, and its report with it
	asset.syncedWallet(false)
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Error("the lost sync was not reported, or only after an index pass")
	}
	asset.dbMutex.Unlock()
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	if n := len(asset.syncData.txListenersDone); n != 1 {
		t.Errorf("%d tx listeners for one sync, want 1", n)
	}
	if !asset.syncData.synced {
		t.Error("a sync still going down reads as ended")
	}
	if asset.Synced() {
		t.Error("the wallet reads as synced after it lost its sync")
	}
}

// TestSyncLostWhileCompleting: a sync that loses its last peer while it
// completes ends with the wallet not synced.
func TestSyncLostWhileCompleting(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncRunning(asset)
	asset.syncedWallet(false) // from the peer's goroutine, ahead of the other's last step
	asset.syncedWallet(true)
	asset.resetSyncData()
	if asset.Synced() {
		t.Error("the wallet reads as synced after its sync ended")
	}
}

// TestIndexTransactionsUnloaded: an index pass that waited for an unload does
// not go on to the unloaded wallet.
func TestIndexTransactionsUnloaded(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	// The unload and the pass queue on it, in this order as long as each gets
	// there within its half second.
	asset.dbMutex.Lock()
	unloaded, indexed := make(chan struct{}), make(chan any, 1)
	go func() {
		asset.Shutdown()
		close(unloaded)
	}()
	time.Sleep(500 * time.Millisecond)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				indexed <- r
			}
		}()
		indexed <- asset.IndexTransactions()
	}()
	time.Sleep(500 * time.Millisecond)
	asset.dbMutex.Unlock()
	<-unloaded
	if got := <-indexed; got != error(utils.ErrDCRNotInitialized) {
		t.Errorf("index pass on an unloaded wallet: %v, want %v", got, utils.ErrDCRNotInitialized)
	}
}

// TestSyncFlagsRead: Synced and IsWaiting may be read at any time while a sync
// starts, runs and ends. The race detector checks the reads.
func TestSyncFlagsRead(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	stop := make(chan struct{})
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				asset.Synced()
				asset.IsWaiting()
			}
		}
	})
	defer reader.Wait()
	defer close(stop)

	startSync(t, asset)
	waitFor(t, "the headers stage", func() bool { return asset.CurrentSyncStage() == HeadersFetchSyncStage })
	if !asset.IsWaiting() {
		t.Error("a sync with no headers does not wait for them")
	}
	asset.fetchHeadersProgress(1, 0)
	if asset.IsWaiting() {
		t.Error("still waiting for headers past the wallet's best block")
	}
	asset.syncedWallet(true)
	if !asset.Synced() {
		t.Error("a synced wallet does not read as synced")
	}
	asset.syncedWallet(false)
	if asset.Synced() {
		t.Error("the wallet reads as synced after it lost its sync")
	}
	asset.CancelSync()
	if !asset.IsWaiting() {
		t.Error("an ended sync does not read as waiting for headers")
	}
}

// TestSpvSyncDuringUnload: a sync whose start is under way when the wallet is
// unloaded is refused. The lock held below stops the start: at its first look
// at the sync, or, held for reading, at the step that makes the sync running.
func TestSpvSyncDuringUnload(t *testing.T) {
	for _, reading := range []bool{false, true} {
		t.Run(fmt.Sprintf("reading=%v", reading), func(t *testing.T) {
			asset, _ := newTestAsset(t, "pass")
			// The lock would stop the shutdown's own cancel too.
			asset.SetNetworkCancelCallback(func() {})
			lock, unlock := asset.syncData.mu.Lock, asset.syncData.mu.Unlock
			if reading {
				lock, unlock = asset.syncData.mu.RLock, asset.syncData.mu.RUnlock
			}
			lock()
			started := make(chan any, 1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						started <- r
					}
				}()
				started <- asset.SpvSync()
			}()
			time.Sleep(500 * time.Millisecond)
			asset.Shutdown()
			unlock()
			if got := <-started; got != error(utils.ErrDCRNotInitialized) {
				t.Errorf("a sync started on an unloaded wallet: %v, want %v", got, utils.ErrDCRNotInitialized)
			}
		})
	}
}

// TestShutdownCancelsBeforeSync: the wallet's contexts are canceled before the
// shutdown looks for a sync to end, so none starts after that look.
func TestShutdownCancelsBeforeSync(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	ctx, cancel := asset.ShutdownContextWithCancel()
	defer cancel()
	var err error
	asset.SetNetworkCancelCallback(func() { err = ctx.Err() })
	asset.Shutdown()
	if err == nil {
		t.Error("the shutdown looked for a sync with the wallet's contexts still running")
	}
}

// headersStage waits until a real sync with no peers waits for headers, where
// it stays, and clears the stage's start time, as the stages after it do.
func headersStage(t *testing.T, asset *Asset) {
	t.Helper()
	waitFor(t, "the headers stage", func() bool { return asset.CurrentSyncStage() == HeadersFetchSyncStage })
	asset.syncData.mu.Lock()
	asset.syncData.activeSyncData.scanStartTime = time.Time{}
	asset.syncData.mu.Unlock()
}

// syncedSync starts a real sync and marks it synced: with no peers it stays
// where a synced wallet's syncer is, running, with its network backend set.
func syncedSync(t *testing.T, asset *Asset) {
	t.Helper()
	startSync(t, asset)
	headersStage(t, asset)
	waitFor(t, "the network backend", func() bool {
		_, err := asset.Internal().DCR.NetworkBackend()
		return err == nil
	})
	asset.syncData.mu.Lock()
	asset.syncData.syncing = false
	asset.syncData.synced = true
	asset.syncData.mu.Unlock()
}

// discoveryBackend stands in for the syncer's network. A gap-limit discovery
// asks it first which addresses are used, as it asks a node's RPC.
type discoveryBackend struct {
	w.OfflineNetworkBackend
	used func(context.Context) error
}

func (b discoveryBackend) UsedAddresses(ctx context.Context, _ []stdaddr.Address) (bitset.Bytes, error) {
	return nil, b.used(ctx)
}

// TestRestartAfterDiscoverUsage: once a gap-limit discovery has ended, a
// restart still stops the sync and starts a new one.
func TestRestartAfterDiscoverUsage(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncedSync(t, asset)
	asset.updateGeneralSyncProgress(&sharedW.GeneralSyncProgress{}) // as a report leaves it
	started := make(chan struct{})
	start := sync.OnceFunc(func() { close(started) })
	asset.Internal().DCR.SetNetworkBackend(discoveryBackend{used: func(context.Context) error {
		start()
		return errors.New("no answer")
	}})
	if err := asset.DiscoverUsage(20); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, started, "the discovery to start")
	waitFor(t, "the discovery to end", func() bool { return !asset.IsSyncing() })
	asset.syncData.mu.RLock()
	active := asset.syncData.activeSyncData
	if active.isAddressDiscovery || !active.scanStartTime.IsZero() || active.addressDiscoveryCompletedOrCanceled != nil ||
		active.genSyncProgress != nil {
		t.Error("the discovery's state outlives it, so the next one reports no progress")
	}
	asset.syncData.mu.RUnlock()
	restartSync(t, asset)
}

// TestDiscoverUsageRefused: a gap-limit discovery starts only on a synced
// wallet, with no other one running.
func TestDiscoverUsageRefused(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	asset.Internal().DCR.SetNetworkBackend(discoveryBackend{used: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}})
	if err := asset.DiscoverUsage(20); err == nil || err.Error() != utils.ErrNotSynced {
		t.Errorf("discovery with no sync: %v, want %s", err, utils.ErrNotSynced)
	}
	syncedSync(t, asset)
	if err := asset.DiscoverUsage(20); err != nil {
		t.Fatal(err)
	}
	if err := asset.DiscoverUsage(20); err == nil || err.Error() != utils.ErrSyncAlreadyInProgress {
		t.Errorf("second discovery: %v, want %s", err, utils.ErrSyncAlreadyInProgress)
	}
}

// TestCancelSyncDuringDiscoverUsage: a cancel ends a running gap-limit
// discovery and the sync under it.
func TestCancelSyncDuringDiscoverUsage(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncedSync(t, asset)
	started, ended := make(chan struct{}), make(chan struct{})
	start, end := sync.OnceFunc(func() { close(started) }), sync.OnceFunc(func() { close(ended) })
	asset.Internal().DCR.SetNetworkBackend(discoveryBackend{used: func(ctx context.Context) error {
		start()
		<-ctx.Done()
		end()
		return ctx.Err()
	}})
	if err := asset.DiscoverUsage(20); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, started, "the discovery to start")
	if !asset.IsAddressDiscovering() {
		t.Error("a running gap-limit discovery is not shown as one")
	}
	select {
	case <-cancelSync(asset):
	case <-time.After(10 * time.Second):
		t.Fatal("CancelSync still waiting for a sync it did not cancel")
	}
	if asset.IsConnectedToDecredNetwork() {
		t.Error("the sync is still running after CancelSync")
	}
	waitClosed(t, ended, "the discovery to end with its sync")
}

// TestRestartDuringDiscoverUsage: a restart cancels a running gap-limit
// discovery, whose own end then leaves the later sync alone.
func TestRestartDuringDiscoverUsage(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncedSync(t, asset)
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	start, cancel := sync.OnceFunc(func() { close(started) }), sync.OnceFunc(func() { close(canceled) })
	asset.Internal().DCR.SetNetworkBackend(discoveryBackend{used: func(ctx context.Context) error {
		start()
		<-ctx.Done()
		cancel()
		<-release
		return ctx.Err()
	}})
	if err := asset.DiscoverUsage(20); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, started, "the discovery to start")
	restartSync(t, asset)
	waitClosed(t, canceled, "the discovery to end with its sync")
	headersStage(t, asset)
	asset.discoverAddressesStarted() // the later sync's own discovery
	close(release)
	time.Sleep(500 * time.Millisecond) // for the old discovery's goroutine to end
	if !asset.IsSyncing() || !asset.IsAddressDiscovering() {
		t.Error("an old discovery's end changed a later sync's state")
	}
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	if asset.syncData.cancelSync == nil || asset.syncData.activeSyncData.addressDiscoveryCompletedOrCanceled == nil {
		t.Error("an old discovery's end cleared a later sync's cancel or progress")
	}
}

// TestCancelSyncKeepsLaterListener: a cancel forgets only the tx listeners it
// waited for, not one a later sync started meanwhile.
func TestCancelSyncKeepsLaterListener(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncRunning(asset)
	release := pinTxListeners(t, asset, 1)
	returned := cancelSync(asset)
	time.Sleep(200 * time.Millisecond) // for the cancel to take its list
	later := make(chan struct{})
	close(later)
	asset.syncData.mu.Lock()
	asset.syncData.txListenersDone = append(asset.syncData.txListenersDone, later)
	asset.syncData.mu.Unlock()
	release()
	waitClosed(t, returned, "CancelSync")
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	if n := len(asset.syncData.txListenersDone); n != 1 || asset.syncData.txListenersDone[0] != later {
		t.Errorf("%d tx listeners left after the cancel, want the later sync's", n)
	}
}

// TestCancelSyncsTogether: two cancels waiting for the same tx listeners both
// return. The later listener makes the first cancel to finish move entries of
// the list, which the race detector sees if the other reads the same one.
func TestCancelSyncsTogether(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	first, second, later := make(chan struct{}), make(chan struct{}), make(chan struct{})
	close(later)
	asset.syncData.mu.Lock()
	asset.syncData.txListenersDone = append(make([]chan struct{}, 0, 3), first, second)
	asset.syncData.mu.Unlock()
	one, other := cancelSync(asset), cancelSync(asset)
	time.Sleep(200 * time.Millisecond) // for both to wait for the first
	asset.syncData.mu.Lock()
	asset.syncData.txListenersDone = append(asset.syncData.txListenersDone, later)
	asset.syncData.mu.Unlock()
	close(first)
	close(second)
	waitClosed(t, one, "a CancelSync")
	waitClosed(t, other, "the other CancelSync")
}

// TestShutdownWaitsHoweverMade: a wallet's shutdown waits for the tx listener
// of a sync that ended before it, whichever way the wallet was made.
func TestShutdownWaitsHoweverMade(t *testing.T) {
	dir := t.TempDir()
	db, err := storm.Open(filepath.Join(dir, "wallets.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Init(&sharedW.Wallet{}); err != nil {
		t.Fatal(err)
	}
	params := &sharedW.InitParams{RootDir: dir, NetType: utils.Simulation, DB: db, DbDriver: "bdb"}
	auth := func(name string) *sharedW.AuthInfo {
		return &sharedW.AuthInfo{Name: name, PrivatePass: "pass",
			PrivatePassType: sharedW.PassphraseTypePass, WordSeedType: sharedW.WordSeed33}
	}
	check := func(how string, a sharedW.Asset, err error) *Asset {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		asset, busy := a.(*Asset), make(chan struct{})
		asset.syncData.mu.Lock()
		asset.syncData.txListenersDone = []chan struct{}{busy}
		asset.syncData.mu.Unlock()
		down := make(chan struct{})
		go func() {
			asset.Shutdown()
			close(down)
		}()
		select {
		case <-down:
			t.Errorf("a %s wallet was unloaded under the sync's tx listener", how)
		case <-time.After(500 * time.Millisecond):
		}
		close(busy)
		waitClosed(t, down, "the shutdown")
		return asset
	}

	a, err := CreateNewWallet(auth("created"), params)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := a.(*Asset).DecryptSeed("pass")
	if err != nil {
		t.Fatal(err)
	}
	xpub, err := a.(*Asset).GetExtendedPubKey(0)
	if err != nil {
		t.Fatal(err)
	}
	created := check("created", a, nil)
	var row sharedW.Wallet
	if err := db.One("ID", created.ID, &row); err != nil {
		t.Fatal(err)
	}
	a, err = LoadExisting(&row, params)
	if err == nil {
		err = a.OpenWallet()
	}
	check("loaded", a, err)
	a, err = RestoreWallet(seed, auth("restored"), params)
	check("restored", a, err)
	a, err = CreateWatchOnlyWallet("watch-only", xpub, params)
	check("watch-only", a, err)
}

// TestShutdownWaitsForEndedSync: a shutdown waits for the tx listener of a
// sync that ended before it, also when an earlier cancel is still waiting.
func TestShutdownWaitsForEndedSync(t *testing.T) {
	for _, canceling := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceling=%v", canceling), func(t *testing.T) {
			asset, _ := newTestAsset(t, "pass")
			syncRunning(asset)
			release := pinTxListeners(t, asset, 1)
			asset.resetSyncData()
			if canceling {
				cancelSync(asset)
				time.Sleep(200 * time.Millisecond)
			}
			down := make(chan struct{})
			go func() {
				asset.Shutdown()
				close(down)
			}()
			select {
			case <-down:
				t.Fatal("the wallet was unloaded under the sync's tx listener")
			case <-time.After(time.Second):
			}
			release()
			select {
			case <-down:
			case <-time.After(5 * time.Second): // under the 10-second give-up in waitTxListeners
				t.Fatal("Shutdown did not return after the listener did")
			}
		})
	}
}
