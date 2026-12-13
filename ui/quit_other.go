//go:build !darwin || ios

package ui

// onAppTerminate does nothing: only macOS terminates the app with no window
// or signal event.
func onAppTerminate(func() bool) {}
