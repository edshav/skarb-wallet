package libwallet

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/assets/wallet/walletdata"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestDeleteUnpreparedBadWallet: a wallet that failed to load before Prepare
// has no root dir, so its data dir is relative. Its delete removes its folder
// under Skarb's root, not a folder of that name under the process's working
// directory; and a folder it cannot remove is reported, with the wallet kept
// listed for another try.
func TestDeleteUnpreparedBadWallet(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	bad := func(id int) (*sharedW.Wallet, string) {
		t.Helper()
		w := &sharedW.Wallet{ID: id, Name: "bad", Type: utils.DCRWalletAsset}
		if err := mgr.params.DB.Save(w); err != nil {
			t.Fatal(err)
		}
		w.SetNetType(mgr.NetType())
		mgr.Assets.DCR.BadWallets[id] = w
		if w.RootDir() != "" {
			t.Fatalf("unprepared wallet's root dir %s, want none", w.RootDir())
		}
		files := filepath.Join(mgr.params.RootDir, w.DataDir())
		if err := os.MkdirAll(files, 0o700); err != nil {
			t.Fatal(err)
		}
		return w, files
	}

	// Another folder of the same relative name under the working directory,
	// as another network's root would hold.
	cwd := t.TempDir()
	t.Chdir(cwd)
	w, files := bad(7)
	decoy := filepath.Join(cwd, w.DataDir())
	if err := os.MkdirAll(decoy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteBadWallet(7); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Errorf("the delete removed %s under the working directory: %v", decoy, err)
	}
	if _, err := os.Stat(files); !os.IsNotExist(err) {
		t.Errorf("the wallet's files %s after its delete: %v, want them gone", files, err)
	}
	if mgr.getbadWallet(7) != nil {
		t.Error("the deleted wallet is still listed")
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // a read-only folder still lets its entries go there, or root's
	}
	_, files = bad(8)
	parent := filepath.Dir(files)
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o700) })
	if err := mgr.DeleteBadWallet(8); err == nil {
		t.Error("delete with the wallet's folder not removable passed")
	}
	if mgr.getbadWallet(8) == nil {
		t.Error("a delete that left the wallet's files dropped it from the list, want it kept for another try")
	}
	var saved sharedW.Wallet
	if err := mgr.params.DB.One("ID", 8, &saved); err != nil {
		t.Errorf("a delete that left the wallet's files removed its record: %v", err)
	}
}

// TestMarkWalletBadClosesFiles: a wallet that fails to open has passed
// Prepare, so its files are open; moving it to the bad wallets closes them,
// as Windows will not remove an open file and its delete would fail at every
// try.
func TestMarkWalletBadClosesFiles(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", "spending pass", sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	mgr.markWalletBad(a)

	db, err := bolt.Open(filepath.Join(a.DataDir(), walletdata.DCRDbName), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("the bad wallet's transaction database is still held: %v", err)
	}
	db.Close()
	// The manager's Shutdown may still reach it, from a snapshot of its
	// wallets taken before the move.
	done := make(chan struct{})
	go func() { a.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a second Shutdown of the bad wallet blocked")
	}
	if err := mgr.DeleteBadWallet(a.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.DataDir()); !os.IsNotExist(err) {
		t.Errorf("the wallet's files after its delete: %v, want them gone", err)
	}
}

// TestDeleteBadWalletRelativeRoot: with a relative app data folder, as a
// relative --appdata gives, a prepared wallet's data dir is relative too; its
// delete removes it where it is, not under the root joined a second time.
func TestDeleteBadWalletRelativeRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	mgr, err := NewAssetsManager("data", filepath.Join("data", "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", "spending pass", sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	files := a.DataDir()
	if filepath.IsAbs(files) {
		t.Fatalf("data dir %s under a relative root is absolute", files)
	}
	mgr.markWalletBad(a)
	if err := mgr.DeleteBadWallet(a.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(files); !os.IsNotExist(err) {
		t.Errorf("the wallet's files %s after its delete: %v, want them gone", files, err)
	}
}
