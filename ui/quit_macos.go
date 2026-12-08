//go:build darwin && !ios

package ui

import giouiApp "gioui.org/app"

// onAppTerminate has macOS ask ask before the app terminates (the app menu's
// Quit, Cmd+Q, a logout): false cancels it. ask runs on the main thread.
func onAppTerminate(ask func() bool) { giouiApp.ShouldTerminate = ask }
