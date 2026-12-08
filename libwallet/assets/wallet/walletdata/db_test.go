package walletdata

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/asdine/storm"
	bolt "go.etcd.io/bbolt"
)

// TestInitializeFailureClosesFile: a database Initialize opens and then
// refuses is closed, so its wallet's folder can be removed on Windows.
func TestInitializeFailureClosesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), DCRDbName)
	db, err := storm.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set(TxBucketName, KeyDbVersion, "not a version"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if _, err := Initialize(path, &struct{ ID int }{}); err == nil {
		t.Fatal("Initialize of a database with an unreadable version passed")
	}
	held, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("the database Initialize refused is still held: %v", err)
	}
	held.Close()
}
