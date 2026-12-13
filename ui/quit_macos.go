//go:build darwin && !ios

package ui

import (
	giouiApp "gioui.org/app"
	"gioui.org/io/system"
)

// onAppTerminate has macOS ask ask before the app terminates (the app menu's
// Quit, Cmd+Q, a logout): false cancels it. ask runs on the main thread.
func onAppTerminate(ask func() bool) { giouiApp.ShouldTerminate = ask }

// raiseForWarning brings the window, and the app if hidden, to the front, so
// a quit warning asked from the Dock or a signal is seen; a minimized window
// is restored.
func raiseForWarning(w *giouiApp.Window) { w.Perform(system.ActionRaise) }
