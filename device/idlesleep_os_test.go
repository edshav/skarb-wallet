package device

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestIdleSleepRegisters: the macOS or Windows inhibitor shows in the
// system's list of sleep blockers while held and is gone after its release. On a CI runner
// (CI=true) a refusal fails the test; elsewhere it skips.
func TestIdleSleepRegisters(t *testing.T) {
	// listed reports Skarb's inhibitor under the kind that stops idle system
	// sleep, not the display's.
	var list []string
	var held func(out string) bool
	switch runtime.GOOS {
	case "darwin":
		list = []string{"pmset", "-g", "assertions"}
		held = func(out string) bool {
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "PreventUserIdleSystemSleep") && strings.Contains(line, inhibitReason) {
					return true
				}
			}
			return false
		}
	case "windows":
		list = []string{"powercfg", "/requests"} // needs an elevated prompt
		held = func(out string) bool {
			_, system, _ := strings.Cut(out, "SYSTEM:")
			system, _, _ = strings.Cut(system, "AWAYMODE:")
			return strings.Contains(system, inhibitReason)
		}
	case "linux":
		// The portal's inhibitor shows in no list Skarb can read; the
		// portal is tested with fake buses, and TestIdleSleepNoPortal
		// checks the failure.
		t.Skip("the desktop portal has no list of inhibitors to check")
	default:
		t.Skipf("no idle-sleep inhibitor on %s", runtime.GOOS)
	}
	unavailable := func(format string, args ...any) {
		t.Helper()
		if os.Getenv("CI") == "true" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	listed := func() bool {
		t.Helper()
		out, err := exec.Command(list[0], list[1:]...).CombinedOutput()
		if err != nil {
			unavailable("%s: %v: %s", strings.Join(list, " "), err, out)
		}
		return held(string(out))
	}

	if listed() {
		t.Fatalf("%q listed before the hold", inhibitReason)
	}
	release, err := holdIdleSleep()
	if err != nil {
		unavailable("hold refused: %v", err)
	}
	if !listed() {
		release()
		t.Fatalf("%q not in %s while held", inhibitReason, strings.Join(list, " "))
	}
	release()
	for i := 0; listed(); i++ { // the list can lag the release
		if i == 20 {
			t.Fatalf("%q still in %s after the release", inhibitReason, strings.Join(list, " "))
		}
		time.Sleep(100 * time.Millisecond)
	}
}
