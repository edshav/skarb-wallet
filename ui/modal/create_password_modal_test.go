package modal

import (
	"testing"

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
