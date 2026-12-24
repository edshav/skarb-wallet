package trading

import (
	"context"
	"time"
)

const refreshTick = 5 * time.Second

// readLoop reads core for a page while it shows, off the frame: every tick,
// and when asked.
type readLoop struct {
	tick   time.Duration
	cancel context.CancelFunc
	wake   chan struct{}
}

func newReadLoop() readLoop {
	return readLoop{tick: refreshTick, wake: make(chan struct{}, 1)}
}

// start runs refresh in the loop, unless the loop runs.
func (l *readLoop) start(refresh func()) {
	if l.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	go func(wake <-chan struct{}, tick time.Duration) {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			refresh()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-wake:
			}
		}
	}(l.wake, l.tick)
}

// stop ends the loop; a read under way finishes.
func (l *readLoop) stop() {
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
}

// refreshSoon asks the loop for a read now.
func (l *readLoop) refreshSoon() {
	select {
	case l.wake <- struct{}{}:
	default: // one is due already
	}
}
