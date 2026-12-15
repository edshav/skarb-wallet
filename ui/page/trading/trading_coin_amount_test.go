package trading

import (
	"testing"

	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// TestCoinAmountParse: 8-decimal text gives atoms exactly; a ninth decimal, a
// sign or an exponent is refused.
func TestCoinAmountParse(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint64
	}{
		{"0.00000001", 1},
		{"21", 2_100_000_000},
		{"0,025", 2_500_000}, // the Ukrainian decimal comma
		{" 1.5 ", 150_000_000},
		{".5", 50_000_000},
		{"92233720368.54775807", 9223372036854775807}, // int64's max
	} {
		if got, err := parseCoinAmount(c.in); err != nil || got != c.want {
			t.Errorf("%q: %d, %v; want %d", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"0.000000001", "-1", "+1", "1e5", "", "0", "0.00000000", "1.2.3", "abc", "92233720368.54775808"} {
		if got, err := parseCoinAmount(in); err == nil {
			t.Errorf("%q: %d, want refused", in, got)
		}
	}
}

// TestCoinAmountFormat: atoms show as decimal text with no trailing zeros, with
// a decimal comma in Ukrainian.
func TestCoinAmountFormat(t *testing.T) {
	defer values.SetUserLanguage(values.DefaultLanguage)
	for _, c := range []struct {
		lang  string
		atoms uint64
		want  string
	}{
		{values.DefaultLanguage, 2_500_000, "0.025 BTC"},
		{values.DefaultLanguage, 2_100_000_000, "21 BTC"},
		{values.DefaultLanguage, 1, "0.00000001 BTC"},
		{values.DefaultLanguage, 0, "0 BTC"},
		{localizable.UKRAINIAN, 2_500_000, "0,025 BTC"},
	} {
		values.SetUserLanguage(c.lang)
		if got := coinAmount(c.atoms, "BTC"); got != c.want {
			t.Errorf("%s, %d: %q, want %q", c.lang, c.atoms, got, c.want)
		}
	}
}
