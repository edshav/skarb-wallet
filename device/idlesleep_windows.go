package device

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procPowerCreateRequest = kernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest    = kernel32.NewProc("PowerSetRequest")
	procPowerClearRequest  = kernel32.NewProc("PowerClearRequest")
)

// reasonContext is REASON_CONTEXT with a simple reason string.
type reasonContext struct {
	version, flags uint32
	reason         *uint16
}

const (
	powerRequestContextSimpleString = 0x1
	powerRequestSystemRequired      = 1
)

// holdIdleSleep sets a power request that keeps the system from idle sleep;
// the display may still turn off.
func holdIdleSleep() (func(), error) {
	reason, err := windows.UTF16PtrFromString(inhibitReason)
	if err != nil {
		return nil, err
	}
	ctx := reasonContext{flags: powerRequestContextSimpleString, reason: reason}
	h, _, err := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&ctx)))
	if windows.Handle(h) == windows.InvalidHandle {
		return nil, fmt.Errorf("PowerCreateRequest: %w", err)
	}
	if ok, _, err := procPowerSetRequest.Call(h, powerRequestSystemRequired); ok == 0 {
		windows.CloseHandle(windows.Handle(h))
		return nil, fmt.Errorf("PowerSetRequest: %w", err)
	}
	return func() {
		procPowerClearRequest.Call(h, powerRequestSystemRequired)
		windows.CloseHandle(windows.Handle(h))
	}, nil
}
