//go:build !darwin || ios

package ui

import giouiApp "gioui.org/app"

// onAppTerminate does nothing: only macOS terminates the app with no window
// or signal event.
func onAppTerminate(func() bool) {}

// raiseForWarning does nothing: Gio's raise on Windows also pins the window on
// top for good, and elsewhere the window that asked to quit is in front.
func raiseForWarning(*giouiApp.Window) {}
