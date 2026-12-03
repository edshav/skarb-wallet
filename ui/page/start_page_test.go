package page

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// TestTradingFailedText checks the start-time failure shows the way out for a
// trading account password mismatch, and only for it.
func TestTradingFailedText(t *testing.T) {
	line := values.String(values.StrTradingPasswordMismatch)
	if line == "" || line == values.StrTradingPasswordMismatch {
		t.Fatalf("no text for %s", values.StrTradingPasswordMismatch)
	}
	for _, c := range []struct {
		err  error
		show bool
	}{
		{fmt.Errorf("unlocking the DEX's VAR wallet: %w: invalid passphrase", libwallet.ErrTradingPasswordMismatch), true},
		{errors.New("unlocking the DEX's VAR wallet: failed to unlock var wallet: wallet not connected"), false},
		{errors.New("logging in to the DEX client: app password error: invalid password"), false},
		{libwallet.ErrTradingWalletUnusable, false},
	} {
		if got := strings.Contains(tradingFailedText(c.err), line); got != c.show {
			t.Errorf("%v: line shown %v, want %v", c.err, got, c.show)
		}
	}
}
