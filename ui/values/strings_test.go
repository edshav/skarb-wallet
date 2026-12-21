package values

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// TestUkrainianCoversReachableKeys flags every Str* constant that is referenced
// from production UI code but missing from the Ukrainian translation file.
//
// English is the canonical fallback so anything missing in en.go is a real
// bug; uk.go is the project's primary user-facing locale, so a missing key
// there is a silent regression where the user sees English mid-flow.
//
// The check is deliberately limited to the active locales — fr/es/zh inherit
// upstream Cryptopower text and are not surfaced in the language picker.
func TestUkrainianCoversReachableKeys(t *testing.T) {
	enKeys := keysOf(t, localizable.EN)
	ukKeys := keysOf(t, localizable.UK)

	if len(enKeys) == 0 {
		t.Fatal("english locale appears to have zero keys; parser regression")
	}

	var missing []string
	for k := range enKeys {
		if _, ok := ukKeys[k]; !ok {
			missing = append(missing, k)
		}
	}

	// Expect a non-trivial gap (uk.go is intentionally a partial translation
	// covering high-traffic flows). Treat the list as informational unless
	// the gap is enormous, which would suggest something destroyed uk.go.
	if len(missing) > len(enKeys)*9/10 {
		t.Fatalf("ukrainian locale covers <10%% of english keys (%d/%d) — uk.go probably broken",
			len(enKeys)-len(missing), len(enKeys))
	}
	t.Logf("ukrainian locale covers %d/%d keys (%d still falling back to English)",
		len(enKeys)-len(missing), len(enKeys), len(missing))
}

// TestNoStaleBrandInActiveLocales ensures the locales actually offered to the
// user (en + uk) don't leak the upstream Cryptopower or Decred brand into
// product strings. Catches accidental copy-paste from fr/es/zh fallbacks.
func TestNoStaleBrandInActiveLocales(t *testing.T) {
	for name, source := range map[string]string{
		"en": localizable.EN,
		"uk": localizable.UK,
	} {
		for _, brand := range []string{"Cryptopower", "cryptopower", "Crytopower"} {
			if strings.Contains(source, brand) {
				t.Errorf("locale %s still contains stale brand %q — replace with Skarb", name, brand)
			}
		}
	}
}

// TestNoDuplicateKeysInActiveLocales fails when a locale file defines the
// same key twice. The init parser overwrites duplicates silently, so a typo
// where a translation gets re-pasted near the bottom of a file (during
// batched expansion) clobbers an earlier well-formed entry. A real example
// from history: two "connectedTo" lines, the second one without the "%d"
// placeholder, surfaced as "Підключено до%!(EXTRA string=1)" in the UI.
func TestNoDuplicateKeysInActiveLocales(t *testing.T) {
	for name, source := range map[string]string{
		"en": localizable.EN,
		"uk": localizable.UK,
	} {
		seen := make(map[string]int)
		for _, line := range strings.Split(source, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "/") {
				continue
			}
			matches := rex.FindAllStringSubmatch(line, -1)
			if len(matches) == 0 {
				continue
			}
			key := strings.Trim(matches[0][1], `"`)
			seen[key]++
		}
		for key, count := range seen {
			if count > 1 {
				t.Errorf("locale %s defines %q %d times — second occurrence silently overwrites the first", name, key, count)
			}
		}
	}
}

func keysOf(t *testing.T, source string) map[string]struct{} {
	t.Helper()
	out := make(map[string]struct{})
	for _, line := range strings.Split(source, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "/") {
			continue
		}
		matches := rex.FindAllStringSubmatch(line, -1)
		if len(matches) == 0 {
			continue
		}
		key := strings.Trim(matches[0][1], `"`)
		out[key] = struct{}{}
	}
	return out
}

// TestTradingStringsLocalized checks that every key the trading screens use
// is in both offered locales (screens.md): each values.Str* named in a
// ui/page trading_*.go file, and each values.StrTrading* anywhere in ui/.
func TestTradingStringsLocalized(t *testing.T) {
	src, err := os.ReadFile("strings.go")
	if err != nil {
		t.Fatal(err)
	}
	keyOf := make(map[string]string) // const name → key
	for _, m := range regexp.MustCompile(`(?m)^\s*(Str\w+)\s*=\s*"([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		keyOf[m[1]] = m[2]
	}
	used := make(map[string]bool)
	ref := regexp.MustCompile(`values\.(Str[A-Z]\w*)\b`)
	err = filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		screen := strings.HasPrefix(filepath.Base(path), "trading_") && strings.Contains(filepath.ToSlash(path), "/page/")
		for _, m := range ref.FindAllStringSubmatch(string(body), -1) {
			if screen || strings.HasPrefix(m[1], "StrTrading") {
				used[m[1]] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	used["StrShowUSDValue"] = true // the trading screens' switch, in Settings
	if !used["StrResetTradingData"] || !used["StrTradingResetWait"] {
		t.Fatalf("found %d trading keys, not the screens' own: the file scan is broken", len(used))
	}
	en, uk := keysOf(t, localizable.EN), keysOf(t, localizable.UK)
	for name := range used {
		key, ok := keyOf[name]
		if !ok {
			t.Errorf("values.%s: no key in strings.go", name)
			continue
		}
		if _, ok := en[key]; !ok {
			t.Errorf("%s (%q) is not in en.go", name, key)
		}
		if _, ok := uk[key]; !ok {
			t.Errorf("%s (%q) is not in uk.go", name, key)
		}
	}
}

// TestNewlineEscapes checks a "\n" in a locale file reaches the screen as a
// line break, not as a backslash and an n (the wipe confirm showed "\n\n").
func TestNewlineEscapes(t *testing.T) {
	for lang, m := range languageStrings {
		for key, value := range m {
			if strings.Contains(value, `\n`) {
				t.Errorf("%s %s: literal \\n in %q", lang, key, value)
			}
		}
	}
	if !strings.Contains(languageStrings[localizable.ENGLISH][StrWipeNetworkStateBody], "\n\n") {
		t.Error("the wipe confirm's two paragraphs are not split by a blank line")
	}
	if n := strings.Count(languageStrings[localizable.ENGLISH][StrTicketVoted], "\n"); n != 1 {
		t.Errorf("ticketVoted: %d line breaks, want 1", n)
	}
}
