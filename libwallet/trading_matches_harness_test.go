//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestActiveMatchesSwap: a real match through its swap. With the maker's swap
// broadcast and no block mined, Skarb, the taker, owes its own swap: the row
// says so, with the maker's lock time as the redeem deadline. Once Skarb's
// redeem confirms, no match is active.
func TestActiveMatchesSwap(t *testing.T) {
	r := newSwapRig(t)
	// The counterparty books first, so Skarb takes and swaps second.
	cpID := r.order(r.cp, "counterparty pass", false)
	t.Cleanup(func() {
		if t.Failed() {
			cancelBooked(t, r.cp, cpID)
		}
	})
	waitFor(t, "the counterparty's order booked", time.Minute, func() bool {
		ord, err := r.cp.Order(cpID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	if got := r.h.mgr.ActiveMatches(); got != nil {
		t.Fatalf("a booked order is no match: %+v", got)
	}
	id := r.order(r.h.core, hStartup, true)
	// Skarb swaps once the maker's swap confirms, so nothing is mined here.
	waitFor(t, "the maker's swap", time.Minute, func() bool {
		m := r.match(id)
		return m != nil && m.Status == order.MakerSwapCast
	})
	m := r.match(id)
	rows := r.h.mgr.ActiveMatches()
	want := ActiveMatch{Base: "VAR", Quote: "BTC", Limit: true, Sell: true, Qty: 1e8,
		RedeemBy: time.UnixMilli(int64(m.Stamp)).UTC().Add(dex.LockTimeMaker(dex.Simnet)), OwnStepDue: true}
	if len(rows) != 1 || rows[0] != want {
		t.Fatalf("Skarb's swap due: rows %+v, want %+v", rows, want)
	}
	r.mined("Skarb's redeem confirmed", 5*time.Minute, func() bool { return r.h.mgr.ActiveMatches() == nil })
}

// TestStayLiveRig leaves a real active match on a data directory for the
// GUI's quit, sync-off and network-switch warnings (step 6's live run): Skarb
// sells VAR as the maker, the counterparty quits once matched, and Skarb's
// swap waits for a refund that no VAR block lets it make. Set
// SKARB_STAY_LIVE_DIR to an empty directory; open it with the GUI as its
// --appdata, with no --network (which turns the network switch off), built
// with the same lock times, and mine no VAR block until
// done: pause the VAR harness's background miner first.
func TestStayLiveRig(t *testing.T) {
	out := os.Getenv("SKARB_STAY_LIVE_DIR")
	if out == "" {
		t.Skip("set SKARB_STAY_LIVE_DIR to leave an active match there")
	}
	r := newSwapRig(t)
	id := r.trade(true, nil)
	waitFor(t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	r.stopCp()
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	if len(r.h.mgr.ActiveMatches()) != 1 {
		t.Fatalf("no active match to leave: %+v", r.match(id))
	}
	matchID := r.match(id).MatchID
	root := filepath.Dir(r.h.mgr.RootDir())
	shutdown(r.h.mgr)
	if err := os.CopyFS(out, os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	// The network from the app config, not --network, which turns the
	// network switch off.
	cfg := fmt.Sprintf(`{"netType":%q}`, utils.Simulation)
	if err := os.WriteFile(filepath.Join(out, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("active match %s left in %s; startup password %q", matchID, out, hStartup)
}
