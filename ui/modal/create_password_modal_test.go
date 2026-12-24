package modal

import (
	"image"
	"runtime"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
)

// TestPasswordError checks a wrong password shows under its field, as the
// field's own error, not as a line above the fields as SetError's does.
func TestPasswordError(t *testing.T) {
	l := &load.Load{AppInfo: &load.AppInfo{}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
	cm := NewCreatePasswordModal(l).EnableName(false).EnableConfirmPassword(false)
	before := len(cm.LayoutComponents())
	cm.SetPasswordError("The startup password is not valid.")
	if got := len(cm.LayoutComponents()); got != before {
		t.Errorf("%d widgets with the error, %d without: want no line above the fields", got, before)
	}
	if !cm.passwordEditor.HasError() {
		t.Error("the password field shows no error")
	}

	// With none set, layout leaves the field's own error, such as the one
	// Handle sets on an empty submit, as it is.
	cm = NewCreatePasswordModal(l).EnableName(false).EnableConfirmPassword(false)
	cm.passwordEditor.SetError("empty")
	cm.LayoutComponents()
	if !cm.passwordEditor.HasError() {
		t.Error("layout cleared the field's own error")
	}
}

// TestDialogTextAsTyped: a dialog hands its callback the texts as submitted,
// whatever happens to the fields while the callback's goroutine starts.
func TestDialogTextAsTyped(t *testing.T) {
	// One thread: the goroutine starts only after the fields have changed.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	type dialog interface {
		Handle(gtx C)
		Layout(gtx C) D
	}
	newLoad := func() *load.Load {
		return &load.Load{
			AppInfo: &load.AppInfo{AssetsManager: &libwallet.AssetsManager{Assets: new(libwallet.Assets)}},
			Theme:   cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false),
		}
	}
	for _, c := range []struct {
		name string
		open func(callback func(texts ...string) bool) (dialog, []*widget.Editor)
		want [2]string
	}{
		{"password", func(callback func(...string) bool) (dialog, []*widget.Editor) {
			cm := NewCreatePasswordModal(newLoad()).EnableConfirmPassword(false).EnableName(true).
				SetPositiveButtonCallback(func(name, password string, _ *CreatePasswordModal) bool { return callback(name, password) })
			cm.walletName.Editor.SetText("my wallet")
			cm.passwordEditor.Editor.SetText("my password")
			cm.btnPositive.Click()
			return cm, []*widget.Editor{cm.walletName.Editor, cm.passwordEditor.Editor}
		}, [2]string{"my wallet", "my password"}},
		{"text", func(callback func(...string) bool) (dialog, []*widget.Editor) {
			tm := NewTextInputModal(newLoad()).
				SetPositiveButtonCallback(func(text string, _ *TextInputModal) bool { return callback(text, "") })
			tm.textInput.Editor.SetText("my text")
			tm.btnPositive.Click()
			return tm, []*widget.Editor{tm.textInput.Editor}
		}, [2]string{"my text", ""}},
		{"watch-only", func(callback func(...string) bool) (dialog, []*widget.Editor) {
			cm := NewCreateWatchOnlyModal(newLoad())
			cm.callback = func(name, pubKey string, _ *CreateWatchOnlyModal) bool { return callback(name, pubKey) }
			cm.walletName.Editor.SetText("my wallet")
			cm.extendedPubKey.Editor.SetText("my key")
			cm.btnPositve.Click()
			return cm, []*widget.Editor{cm.walletName.Editor, cm.extendedPubKey.Editor}
		}, [2]string{"my wallet", "my key"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, drawn := make(chan [2]string, 1), make(chan struct{})
			defer close(drawn)
			d, fields := c.open(func(texts ...string) bool {
				got <- [2]string{texts[0], texts[1]}
				<-drawn
				return false
			})
			router := new(input.Router)
			gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Now: time.Now(),
				Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 600))}
			for range 3 {
				d.Handle(gtx)
				for _, field := range fields {
					field.SetText("changed")
				}
				d.Layout(gtx)
				router.Frame(gtx.Ops)
				gtx.Ops.Reset()
			}
			select {
			case texts := <-got:
				if texts != c.want {
					t.Errorf("the callback got %q, want %q", texts, c.want)
				}
			case <-time.After(10 * time.Second):
				t.Error("the dialog did not run its callback")
			}
		})
	}
}
