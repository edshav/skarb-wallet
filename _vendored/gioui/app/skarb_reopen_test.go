package app

// Skarb's patch: a Window used again after its DestroyEvent, as Skarb does
// to show a warning once the user has closed the window.

import (
	"testing"
	"time"
)

type animDriver struct {
	driver
	anim []bool
}

func (d *animDriver) SetAnimating(a bool) { d.anim = append(d.anim, a) }

// within fails t if fn does not return within a second.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("%s blocks", what)
	}
}

// TestTimerAfterReopen: a delayed invalidate, such as a caret blink, after the
// window was destroyed and opened again, and a second destroy, do not block on
// the first window's stopped timer goroutine.
func TestTimerAfterReopen(t *testing.T) {
	w := new(Window)
	w.scheduleInvalidate(time.Now().Add(time.Hour))
	w.processEvent(DestroyEvent{})
	within(t, "an invalidate scheduled after reopening", func() { w.scheduleInvalidate(time.Now().Add(time.Hour)) })
	within(t, "the second destroy", func() { w.processEvent(DestroyEvent{}) })
	within(t, "a destroy with no timer running", func() { w.processEvent(DestroyEvent{}) })
}

// TestAnimatingAfterReopen: an animation running when the window was destroyed
// is started again on the new window's driver.
func TestAnimatingAfterReopen(t *testing.T) {
	w := new(Window)
	w.driver = &animDriver{}
	w.setNextFrame(time.Time{})
	w.updateAnimation()
	w.processEvent(DestroyEvent{})
	reopened := &animDriver{}
	w.driver = reopened
	w.setNextFrame(time.Time{})
	w.updateAnimation()
	if n := len(reopened.anim); n == 0 || !reopened.anim[n-1] {
		t.Fatalf("the reopened window's driver was not told to animate: %v", reopened.anim)
	}
}
