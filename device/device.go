package device

import (
	"context"
	"errors"
	"time"

	"gioui.org/app"
	"gioui.org/io/event"
)

var ErrNotAvailable = errors.New("current OS not supported")

type Device struct {
	*device
	idleSleep idleSleep
}

func NewDevice(w *app.Window) *Device {
	return &Device{
		device:    newDevice(w),
		idleSleep: idleSleep{hold: holdIdleSleep},
	}
}

func (d *Device) SetScreenAwake(isOn bool) error {
	return d.setScreenAwake(isOn)
}

// KeepAwakeWhile holds the operating system's idle-sleep inhibitor while
// active reports true, asked every tick, until ctx ends.
func (d *Device) KeepAwakeWhile(ctx context.Context, tick time.Duration, active func() bool) {
	d.idleSleep.run(ctx, tick, active)
}

// IdleSleepFailed reports whether a DEX match is active and the system
// refused the idle-sleep inhibitor: the trading screens show
// values.StrCannotKeepAwake then.
func (d *Device) IdleSleepFailed() bool { return d.idleSleep.Failed() }

func (d *Device) ProcessEvent(w *app.Window) event.Event {
	evt := w.Event()
	switch e := evt.(type) {
	case app.FrameEvent:
		return e
	case app.ViewEvent:
		d.listenEvents(evt)
		return e
	default:
		return evt
	}
}
