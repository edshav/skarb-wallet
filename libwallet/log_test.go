package libwallet

import (
	"os"
	"path/filepath"
	"testing"
)

// A network switch builds the new manager before the old one shuts down, so
// the new manager's rotator must close the previous one's file.
func TestInitLogRotatorClosesPrevious(t *testing.T) {
	dir := t.TempDir() // first, so its removal runs after the close below
	saved := logRotator
	t.Cleanup(func() {
		logRotator.Close()
		logRotator = saved
	})

	if err := initLogRotator(filepath.Join(dir, "first.log")); err != nil {
		t.Fatal(err)
	}
	first := logRotator
	second := filepath.Join(dir, "second.log")
	if err := initLogRotator(second); err != nil {
		t.Fatal(err)
	}
	// A second Close of a closed file fails on every OS.
	if first.Close() == nil {
		t.Error("the previous rotator's file is still open after a second initLogRotator")
	}
	logRotator.Write([]byte("x\n"))
	if b, err := os.ReadFile(second); err != nil || string(b) != "x\n" {
		t.Errorf("the new rotator's file holds %q (%v), want the line written to it", b, err)
	}
}
