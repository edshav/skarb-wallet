package device

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// fakeInhibitor counts holds and releases; fail makes the next holds fail.
type fakeInhibitor struct {
	holds, releases int
	fail            error
}

func (f *fakeInhibitor) hold() (func(), error) {
	if f.fail != nil {
		return nil, f.fail
	}
	f.holds++
	return func() { f.releases++ }, nil
}

// TestIdleSleepFollow: the inhibitor is held once while a match is active,
// released when none is, and its failure shows until it is held or no
// longer wanted.
func TestIdleSleepFollow(t *testing.T) {
	f := &fakeInhibitor{}
	g := &idleSleep{hold: f.hold}
	check := func(what string, holds, releases int, failed bool) {
		t.Helper()
		if f.holds != holds || f.releases != releases || g.Failed() != failed {
			t.Fatalf("%s: holds %d, releases %d, failed %v; want %d, %d, %v", what, f.holds, f.releases, g.Failed(), holds, releases, failed)
		}
	}

	g.step(false)
	check("no match", 0, 0, false)
	g.step(true)
	g.step(true)
	check("a match on two ticks", 1, 0, false)
	g.step(false)
	check("the last match ended", 1, 1, false)
	g.step(false)
	check("still none", 1, 1, false)

	f.fail = errors.New("refused")
	g.step(true)
	check("a match, the hold refused", 1, 1, true)
	g.step(true)
	check("refused again", 1, 1, true)
	f.fail = nil
	g.step(true)
	check("the hold taken on a later tick", 2, 1, false)

	f.fail = errors.New("refused")
	g.step(false)
	g.step(true)
	check("refused after a release", 2, 2, true)
	g.step(false)
	check("no match after a refusal", 2, 2, false)
}

// TestIdleSleepRunReleases: the inhibitor held when the run ends is released.
func TestIdleSleepRunReleases(t *testing.T) {
	f := &fakeInhibitor{}
	g := &idleSleep{hold: f.hold}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.run(ctx, time.Millisecond, func() bool { return true }); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done
	if f.holds != 1 || f.releases != 1 {
		t.Fatalf("holds %d, releases %d after the run ended; want 1, 1", f.holds, f.releases)
	}
}

// TestIdleSleepRunFollows: at its ticks, run takes the inhibitor when a match
// starts and lets it go when the last one ends.
func TestIdleSleepRunFollows(t *testing.T) {
	var active atomic.Bool
	var holds, releases atomic.Int32
	g := &idleSleep{hold: func() (func(), error) {
		holds.Add(1)
		return func() { releases.Add(1) }, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.run(ctx, time.Millisecond, active.Load); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(2 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: holds %d, releases %d", what, holds.Load(), releases.Load())
			}
		}
	}
	active.Store(true)
	waitFor("a match started, want 1 hold", func() bool { return holds.Load() == 1 })
	active.Store(false)
	waitFor("the last match ended, want 1 release", func() bool { return releases.Load() == 1 })
}
