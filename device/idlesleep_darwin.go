//go:build darwin && !ios

package device

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <IOKit/pwr_mgt/IOPMLib.h>

static IOReturn skarbHoldIdleSleep(const char *reason, IOPMAssertionID *id) {
	CFStringRef r = CFStringCreateWithCString(kCFAllocatorDefault, reason, kCFStringEncodingUTF8);
	IOReturn ret = IOPMAssertionCreateWithName(kIOPMAssertionTypePreventUserIdleSystemSleep,
		kIOPMAssertionLevelOn, r, id);
	CFRelease(r);
	return ret;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// holdIdleSleep takes a power assertion that prevents idle system sleep; the
// display may still sleep.
func holdIdleSleep() (func(), error) {
	reason := C.CString(inhibitReason)
	defer C.free(unsafe.Pointer(reason))
	var id C.IOPMAssertionID
	if ret := C.skarbHoldIdleSleep(reason, &id); ret != C.kIOReturnSuccess {
		return nil, fmt.Errorf("IOPMAssertionCreateWithName: error 0x%x", uint32(ret))
	}
	return func() { C.IOPMAssertionRelease(id) }, nil
}
