package device

import (
	"context"
	"sync/atomic"
	"time"
)

// inhibitReason is what the system's list of sleep blockers shows for Skarb.
const inhibitReason = "Skarb Wallet: a swap is in progress"

// idleSleep holds the operating system's idle-sleep inhibitor while a DEX
// match is active.
type idleSleep struct {
	hold    func() (release func(), err error)
	release func() // set while the inhibitor is held
	failed  atomic.Bool
}

// Failed reports whether a match is active and the inhibitor could not be
// held.
func (s *idleSleep) Failed() bool { return s.failed.Load() }

// step holds the inhibitor if active and it is not held yet, and releases
// it if not active. A refused hold is tried again at the next step.
func (s *idleSleep) step(active bool) {
	switch {
	case active && s.release == nil:
		release, err := s.hold()
		if err != nil {
			if !s.failed.Swap(true) {
				log.Errorf("Cannot keep the computer awake for the active DEX matches: %v", err)
			}
			return
		}
		s.release = release
		s.failed.Store(false)
		log.Info("Holding off idle sleep: a DEX match is active")
	case !active:
		if s.release != nil {
			s.release()
			s.release = nil
			log.Info("Idle sleep allowed again: no DEX match is active")
		}
		s.failed.Store(false)
	}
}

// run calls step with active's answer every tick until ctx ends, then
// releases the inhibitor.
func (s *idleSleep) run(ctx context.Context, tick time.Duration, active func() bool) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		s.step(active())
		select {
		case <-ctx.Done():
			s.step(false)
			return
		case <-t.C:
		}
	}
}
