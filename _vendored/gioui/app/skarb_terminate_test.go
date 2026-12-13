//go:build darwin && !ios

package app

// Skarb's patch: the answer macOS gets when it asks to terminate the app.

import "testing"

func TestShouldTerminate(t *testing.T) {
	defer func(f func() bool) { ShouldTerminate = f }(ShouldTerminate)
	for _, tc := range []struct {
		name string
		hook func() bool
		want int
	}{
		{"no hook", nil, 1},
		{"hook allows", func() bool { return true }, 1},
		{"hook cancels", func() bool { return false }, 0},
	} {
		ShouldTerminate = tc.hook
		if got := int(gio_onShouldTerminate()); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}
