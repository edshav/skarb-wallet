//go:build !(darwin && !ios) && !windows && !(linux && !android)

package device

func holdIdleSleep() (func(), error) { return nil, ErrNotAvailable }
