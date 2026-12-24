package root

import (
	"errors"
	"image"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/monetarium/skarb-wallet/app"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
)

// fakeWallet answers the questions auto-sync asks and records what is
// saved; any other call panics.
type fakeWallet struct {
	sharedW.Asset
	autoSync, connected, locked, watchOnly, discovered bool
	saved                                              map[string]any
}

func (w fakeWallet) SaveUserConfigValue(key string, value any) { w.saved[key] = value }

// ReadBoolConfigValueForKey reads autoSync as a saved true; with it false the
// key is unset, so the caller's default applies.
func (w fakeWallet) ReadBoolConfigValueForKey(key string, def bool) bool {
	if key == sharedW.AutoSyncConfigKey && w.autoSync {
		return true
	}
	return def
}
func (w fakeWallet) IsConnectedToNetwork() bool       { return w.connected }
func (w fakeWallet) IsLocked() bool                   { return w.locked }
func (w fakeWallet) IsWatchingOnlyWallet() bool       { return w.watchOnly }
func (w fakeWallet) ContainsDiscoveredAccounts() bool { return w.discovered }

// TestSyncOffAtStart: the trading wallet counts as without sync at start
// unless it syncs already or auto-sync starts it.
func TestSyncOffAtStart(t *testing.T) {
	for _, c := range []struct {
		name string
		w    sharedW.Asset
		want bool
	}{
		{"no trading wallet", nil, false},
		{"syncing", fakeWallet{connected: true}, false},
		{"auto-sync starts it", fakeWallet{autoSync: true, locked: true, discovered: true}, false},
		{"auto-sync starts a watch-only wallet", fakeWallet{autoSync: true, locked: true, watchOnly: true}, false},
		{"auto-sync starts an unlocked wallet", fakeWallet{autoSync: true}, false},
		{"auto-sync not set", fakeWallet{discovered: true}, true},
		{"auto-sync skips it, locked with no accounts found", fakeWallet{autoSync: true, locked: true}, true},
	} {
		if got := syncOffAtStart(c.w); got != c.want {
			t.Errorf("%s: sync off %v, want %v", c.name, got, c.want)
		}
	}
}

// TestOverviewSelected: Overview is highlighted only while neither a wallet
// nor a Trading coin page is open.
func TestOverviewSelected(t *testing.T) {
	for _, c := range []struct {
		name     string
		walletID int
		coinOpen bool
		want     bool
	}{
		{"Overview open", -1, false, true},
		{"a wallet open", 3, false, false},
		{"a coin page open", -1, true, false},
	} {
		if got := overviewSelected(c.walletID, c.coinOpen); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestTurnSyncOn: "Turn sync on" runs the sync switch and saves its outcome
// as the wallet's auto-sync choice, as the switch's other callers do; a
// running sync is not toggled off.
func TestTurnSyncOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		w := fakeWallet{saved: map[string]any{}}
		var toggled int
		turnSyncOn(w, func(got sharedW.Asset, unlock load.NeedUnlockRestore) {
			toggled++
			unlock(on)
		})
		if toggled != 1 || w.saved[sharedW.AutoSyncConfigKey] != on {
			t.Errorf("sync started %v: toggled %d, saved auto-sync %v; want 1, %v", on, toggled, w.saved[sharedW.AutoSyncConfigKey], on)
		}
	}
	w := fakeWallet{connected: true, saved: map[string]any{}}
	turnSyncOn(w, func(sharedW.Asset, load.NeedUnlockRestore) { t.Error("a running sync toggled") })
}

// syncWallet is a wallet whose sync start returns syncErr.
type syncWallet struct {
	sharedW.Asset
	locked, connected bool
	passErr, syncErr  error
}

func (w *syncWallet) IsLocked() bool             { return w.locked }
func (w *syncWallet) IsConnectedToNetwork() bool { return w.connected }
func (w *syncWallet) GetWalletName() string      { return "w" }
func (w *syncWallet) LockWallet()                { w.locked = true }
func (w *syncWallet) SpvSync() error             { return w.syncErr }
func (w *syncWallet) UnlockWallet(string) error {
	if w.passErr == nil {
		w.locked = false
	}
	return w.passErr
}

// TestUnlockForSync: a wallet unlocked only to start its sync is locked again
// if the sync does not start.
func TestUnlockForSync(t *testing.T) {
	failed := errors.New("failed")
	for _, c := range []struct {
		name       string
		w          syncWallet
		wantLocked bool
	}{
		{"sync refused", syncWallet{locked: true, syncErr: failed}, true},
		{"sync started", syncWallet{locked: true}, false},
		{"sync refused, unlocked before", syncWallet{syncErr: failed}, false},
		{"another sync runs", syncWallet{locked: true, connected: true, syncErr: failed}, false},
		{"wrong password", syncWallet{locked: true, passErr: failed}, true},
	} {
		start, err := unlockForSync(&c.w, "pass")
		if err != c.w.passErr {
			t.Errorf("%s: error %v, want %v", c.name, err, c.w.passErr)
		}
		if err == nil {
			start()
		}
		if c.w.locked != c.wantLocked {
			t.Errorf("%s: locked %v, want %v", c.name, c.w.locked, c.wantLocked)
		}
	}
}

// promptWallet is a locked wallet with no accounts found: the sync switch asks
// for its password.
type promptWallet struct {
	syncWallet
	password string
	relocked chan struct{}
}

func (w *promptWallet) UnlockWallet(password string) error {
	w.password = password
	return w.syncWallet.UnlockWallet(password)
}

func (w *promptWallet) IsWatchingOnlyWallet() bool       { return false }
func (w *promptWallet) ContainsDiscoveredAccounts() bool { return false }
func (w *promptWallet) LockWallet()                      { close(w.relocked) }

// TestSyncPromptLocksAgain: the password typed into the sync switch's dialog
// unlocks the wallet only for its sync.
func TestSyncPromptLocksAgain(t *testing.T) {
	th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
	hp := NewHomePage(&load.Load{AppInfo: &load.AppInfo{}, Theme: th})
	nav := app.NewSimpleWindowNavigator(func() {})
	hp.OnAttachedToNavigator(nav)
	w := &promptWallet{
		syncWallet: syncWallet{locked: true, syncErr: errors.New("no sync")},
		relocked:   make(chan struct{}),
	}
	hp.toggleWalletSync(w, nil)
	prompt := nav.TopModal()
	if prompt == nil {
		t.Fatal("the sync switch did not ask for the password")
	}
	router := new(input.Router)
	gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Now: time.Now(),
		Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 600))}
	frame := func() {
		prompt.Handle(gtx)
		prompt.Layout(gtx)
		router.Frame(gtx.Ops)
		gtx.Ops.Reset()
	}
	frame()
	frame() // the password field has the focus from here
	router.Queue(key.EditEvent{Text: "pass"})
	frame()
	router.Queue(key.Event{Name: key.NameReturn, State: key.Press})
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		frame() // the dialog takes the key in a later frame
		select {
		case <-w.relocked:
			if w.password != "pass" {
				t.Errorf("the wallet got the password %q, want %q", w.password, "pass")
			}
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Error("the wallet stays unlocked after its sync did not start")
}
