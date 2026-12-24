package seedbackup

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

// seedWallet reports what it is asked to verify; any other call panics.
type seedWallet struct {
	sharedW.Asset
	asked chan [2]string
}

func (w seedWallet) VerifySeedForWallet(seed, password string) (bool, error) {
	w.asked <- [2]string{seed, password}
	return false, errors.New("refused")
}

// TestVerifySeedAsEntered: the wallet is asked about the seed as it was when
// the password dialog opened, typed or picked word by word.
func TestVerifySeedAsEntered(t *testing.T) {
	for _, c := range []struct {
		name  string
		typed bool
		want  string
	}{
		{"typed", true, "typed words"},
		{"picked", false, "picked words"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := &load.Load{AppInfo: &load.AppInfo{}, Theme: cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)}
			w := seedWallet{asked: make(chan [2]string, 1)}
			pg := NewVerifySeedPage(l, w, "", sharedW.WordSeed33, nil)
			nav := app.NewSimpleWindowNavigator(func() {})
			pg.OnAttachedToNavigator(nav)
			pg.toggleSeedInput.SetChecked(c.typed)
			pg.seedInputEditor.Editor.SetText("typed words")
			pg.multiSeedList = []shuffledSeedWords{{words: []string{"picked", "changed"}}, {words: []string{"words", "changed"}}}

			pg.verifySeed()
			pg.seedInputEditor.Editor.SetText("changed")
			pg.multiSeedList[0].selectedIndex = 1

			prompt := nav.TopModal()
			if prompt == nil {
				t.Fatal("no password dialog")
			}
			router := new(input.Router)
			gtx := layout.Context{Ops: new(op.Ops), Source: router.Source(), Now: time.Now(),
				Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(image.Pt(800, 600))}
			frame := func() {
				prompt.Handle(gtx)
				prompt.Layout(gtx)
				_ = pg.seedInputEditor.Editor.Text() // the page reads it in every frame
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
				case got := <-w.asked:
					if want := [2]string{c.want, "pass"}; got != want {
						t.Errorf("the wallet was asked about %q, want %q", got, want)
					}
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			t.Error("the wallet was not asked about the seed")
		})
	}
}
