package libwallet

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// TestMobileHasNoDEXClient: Skarb's android and ios builds leave out the DEX
// client, so a mobile build has no trading; the desktop build has it, which
// shows the list is read.
func TestMobileHasNoDEXClient(t *testing.T) {
	const dexCore = "decred.org/dcrdex/client/core"
	for _, tc := range []struct {
		goos string
		want bool
	}{{"android", false}, {"ios", false}, {runtime.GOOS, true}} {
		cmd := exec.Command("go", "list", "-deps", ".")
		cmd.Dir = ".." // Skarb's main package
		cmd.Env = append(os.Environ(), "GOOS="+tc.goos, "GOARCH=arm64", "CGO_ENABLED=1")
		if tc.goos == runtime.GOOS {
			cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: go list: %v: %s", tc.goos, err, out)
		}
		if got := strings.Contains("\n"+string(out), "\n"+dexCore+"\n"); got != tc.want {
			t.Errorf("%s build lists %s: %v, want %v", tc.goos, dexCore, got, tc.want)
		}
	}
}
