package components

import (
	"image"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/hdkeychain"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// TestWalletSetupAsTyped: a wallet is created or imported from the fields as
// submitted, whatever happens to them while the work's goroutine starts.
func TestWalletSetupAsTyped(t *testing.T) {
	// One thread: the goroutine starts only after the fields have changed.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	dir := t.TempDir()
	mgr, err := libwallet.NewAssetsManager(dir, filepath.Join(dir, "logs"), libutils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	// submit fills the page in, submits it and returns the new wallet, or the
	// error staged for the key's field.
	submit := func(t *testing.T, name, pass, xpub string) (sharedW.Asset, string) {
		var created sharedW.Asset
		l := &load.Load{AppInfo: &load.AppInfo{AssetsManager: mgr}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
		pg := NewCreateWallet(l, func(w sharedW.Asset) { created = w }, libutils.DCRWalletAsset)
		pg.OnAttachedToNavigator(app.NewSimpleWindowNavigator(func() {}))
		pg.OnNavigatedTo()
		pg.walletName.Editor.SetText(name)
		pg.passwordEditor.Editor.SetText(pass)
		pg.confirmPasswordEditor.Editor.SetText(pass)
		pg.watchOnlyWalletHex.Editor.SetText(xpub)
		if xpub == "" {
			pg.selectedWalletAction = 0
			pg.continueBtn.Click()
		} else {
			pg.selectedWalletAction = 1
			pg.watchOnlyCheckBox.CheckBox.Value = true
			pg.importBtn.Click()
		}
		router := new(input.Router)
		gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Now: time.Now(),
			Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 600))}
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if pg.pendingErrApply.Load() {
				return nil, pg.stagedXpubErr
			}
			pg.HandleUserInteractions(gtx)
			if created != nil {
				return created, ""
			}
			pg.walletName.Editor.SetText("changed")
			pg.passwordEditor.Editor.SetText("changed")
			pg.watchOnlyWalletHex.Editor.SetText("changed")
			pg.Layout(gtx)
			router.Frame(gtx.Ops)
			gtx.Ops.Reset()
		}
		t.Fatal("the page did nothing")
		return nil, ""
	}

	const name, pass = "my wallet", " my pass "
	w, _ := submit(t, name, pass, "")
	if w == nil {
		t.Fatal("no wallet created")
	}
	if got := w.GetWalletName(); got != name {
		t.Errorf("wallet created as %q, want %q", got, name)
	}
	if err := w.(*dcr.Asset).CheckPassphrase(pass); err != nil {
		t.Errorf("the typed password does not open the new wallet: %v", err)
	}

	master, err := hdkeychain.NewMaster(make([]byte, 32), chaincfg.SimNetParams())
	if err != nil {
		t.Fatal(err)
	}
	xpub := master.Neuter().String()
	if _, got := submit(t, name, "", xpub); got != values.StringF(values.StrWalletExist, name) {
		t.Errorf("import under a used name: error %q", got)
	}
	w, msg := submit(t, "watch", "", xpub)
	if w == nil {
		t.Fatalf("no wallet imported: %s", msg)
	}
	if got := w.GetWalletName(); got != "watch" {
		t.Errorf("wallet imported as %q, want %q", got, "watch")
	}
	if _, got := submit(t, "watch again", "", xpub); got != values.String(values.StrXpubWalletExist) {
		t.Errorf("import of a key in use: error %q", got)
	}
	if id, err := mgr.DCRWalletWithXPub(xpub); err != nil || id != w.GetWalletID() {
		t.Errorf("wallet with the typed key: %d, %v; want %d", id, err, w.GetWalletID())
	}
}
