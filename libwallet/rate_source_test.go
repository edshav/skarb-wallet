//go:build !android && !ios

package libwallet

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// newRateManager is a manager on net with trading on, whose rate source asks
// a local server that counts the requests and answers with *reply, or fails
// while *reply is empty.
func newRateManager(t *testing.T, net utils.NetworkType) (mgr *AssetsManager, reply *atomic.Value, requests *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	// Opened on simnet, where no refresh loop runs: the tests call refresh.
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, 1); err != nil {
		t.Fatal(err)
	}
	reply, requests = new(atomic.Value), new(atomic.Int32)
	reply.Store(`[{"id":"btc-bitcoin","symbol":"BTC","quotes":{"USD":{"price":60000}}}]`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		body := reply.Load().(string)
		if body == "" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	setForTest(t, &coinpaprikaURL, srv.URL)
	mgr.params.NetType = net
	return mgr, reply, requests
}

// setForTest sets *v until the test ends.
func setForTest[T any](t *testing.T, v *T, to T) {
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

// TestRateLoop: a manager opened on mainnet, with a VARDEX server there, asks
// for the rates by itself.
func TestRateLoop(t *testing.T) {
	newRateManager(t, utils.Simulation) // its server, for coinpaprikaURL
	setForTest(t, &rateCheck, time.Millisecond)
	setForTest(t, &vardexHosts, map[utils.NetworkType]string{utils.Mainnet: "vardex.invalid:7232"})
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Mainnet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, 1); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); !mgr.RateSource.Ready(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no rates")
		}
	}
}

// TestRateSourceOff: no request with "Show USD value" off, at start or turned
// off later, with trading off, or on testnet and simnet. With it on, privacy
// off and the rate choice quick setup stores, Skarb's own USD spots stay off.
func TestRateSourceOff(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		net  utils.NetworkType
		set  func(mgr *AssetsManager)
		want int32
	}{
		{"on by default", utils.Mainnet, func(*AssetsManager) {}, 1},
		{"turned off", utils.Mainnet, func(m *AssetsManager) { m.SetShowUSDValue(false) }, 0},
		{"trading off", utils.Mainnet, func(m *AssetsManager) { m.appConfigDelete(tradingWalletKey) }, 0},
		{"testnet", utils.Testnet, func(*AssetsManager) {}, 0},
		{"simnet", utils.Simulation, func(*AssetsManager) {}, 0},
		{"privacy mode, which the row does not read", utils.Mainnet, func(m *AssetsManager) { m.SetPrivacyMode(true) }, 1},
	} {
		mgr, _, requests := newRateManager(t, tc.net)
		tc.set(mgr)
		mgr.refreshRates(t.Context(), now)
		if got := requests.Load(); got != tc.want {
			t.Errorf("%s: %d requests, want %d", tc.name, got, tc.want)
		}
	}

	// Turned off while the loop runs, then on again.
	mgr, _, requests := newRateManager(t, utils.Mainnet)
	mgr.refreshRates(t.Context(), now)
	mgr.SetShowUSDValue(false)
	mgr.refreshRates(t.Context(), now.Add(2*time.Hour))
	if got := requests.Load(); got != 1 {
		t.Errorf("%d requests after it was turned off, want the 1 before", got)
	}
	mgr.SetShowUSDValue(true)
	mgr.refreshRates(t.Context(), now.Add(2*time.Hour+time.Second))
	if got := requests.Load(); got != 2 {
		t.Errorf("%d requests after it was turned on again, want 2", got)
	}

	mgr.SetPrivacyMode(false)
	mgr.SaveAppConfigValue(sharedW.CurrencyConversionConfigKey, "Binance")
	if !mgr.ShowUSDValue() || mgr.ExchangeRateFetchingEnabled() {
		t.Errorf("show USD value %v, Skarb's own USD spots %v, want on and off", mgr.ShowUSDValue(), mgr.ExchangeRateFetchingEnabled())
	}
}

// TestRateRefresh: one request an hour, the next 5 minutes after a failed one;
// a failed refresh, or a coin missing from the reply or with an absurd price,
// keeps the rate with the time it was fetched.
func TestRateRefresh(t *testing.T) {
	mgr, reply, requests := newRateManager(t, utils.Mainnet)
	if mgr.RateSource.Ready() || mgr.RateSource.GetTicker(values.BTCUSDTMarket) != nil {
		t.Error("a rate before the first refresh")
	}
	start := time.Now()
	mgr.refreshRates(t.Context(), start)
	mgr.refreshRates(t.Context(), start.Add(59*time.Minute))
	if got := requests.Load(); got != 1 {
		t.Errorf("%d requests in the first hour, want 1", got)
	}
	start = start.Add(time.Hour)
	mgr.refreshRates(t.Context(), start)
	want := int32(2)
	if got := requests.Load(); got != want {
		t.Errorf("%d requests after an hour, want %d", got, want)
	}
	for i, c := range []struct {
		body   string
		failed bool
	}{
		{"", true},
		{"[]", false},
		{`[{"id":"btc-bitcoin","quotes":{"USD":{"price":0}}}]`, false},
		{`[{"id":"btc-bitcoin","quotes":{"USD":{"price":1e9}}}]`, false},
		{`[{"id":"btc-bitcoin","quotes":{"USD":{"price":-1}}}]`, false},
		{`[{"id":"btc-bitcoin","quotes":{"USD":{"price":1}}},{"id":5}]`, true},
		{"not JSON", true},
	} {
		reply.Store(c.body)
		at := start.Add(time.Duration(i+1) * 2 * time.Hour)
		mgr.refreshRates(t.Context(), at)
		mgr.refreshRates(t.Context(), at.Add(5*time.Minute-time.Second))
		if want++; requests.Load() != want {
			t.Errorf("reply %q: %d requests, want %d", c.body, requests.Load(), want)
		}
		mgr.refreshRates(t.Context(), at.Add(5*time.Minute))
		if c.failed {
			want++
		}
		if requests.Load() != want {
			t.Errorf("reply %q, 5 minutes later: %d requests, want %d", c.body, requests.Load(), want)
		}
		tk := mgr.RateSource.GetTicker(values.BTCUSDTMarket)
		if tk == nil || tk.LastTradePrice != 60000 || tk.Fetched != start.Round(0) { // wall clock only
			t.Errorf("reply %q: %+v, want the last good 60000 of %v", c.body, tk, start)
		}
	}

	// The clock set back by more than 12 hours.
	mgr.refreshRates(t.Context(), start.Add(-2*time.Hour))
	if want++; requests.Load() != want {
		t.Errorf("%d requests after the clock was set back, want %d", requests.Load(), want)
	}

	// A reply past the size limit is refused, not read whole.
	reply.Store("[" + strings.Repeat(" ", rateReplyLimit) + `{"id":"btc-bitcoin","quotes":{"USD":{"price":1}}}]`)
	mgr.refreshRates(t.Context(), start)
	if tk := mgr.RateSource.GetTicker(values.BTCUSDTMarket); requests.Load() != want+1 || tk.LastTradePrice != 60000 {
		t.Errorf("a reply past the limit: %d requests, %+v", requests.Load(), tk)
	}
	// One of 2 MiB, about the real reply's size, is read.
	reply.Store("[" + strings.Repeat(" ", 2<<20) + `{"id":"btc-bitcoin","quotes":{"USD":{"price":2}}}]`)
	mgr.refreshRates(t.Context(), start.Add(5*time.Minute))
	if tk := mgr.RateSource.GetTicker(values.BTCUSDTMarket); tk.LastTradePrice != 2 {
		t.Errorf("a 2 MiB reply: %+v, want its price of 2", tk)
	}
}

// TestCoinpaprikaIDs: tickers are matched by Coinpaprika's id, so a later
// token of the same symbol does not replace a coin's rate, and Decred's price
// is never VAR's, whose wallet has the DCR market.
func TestCoinpaprikaIDs(t *testing.T) {
	mgr, reply, _ := newRateManager(t, utils.Mainnet)
	reply.Store(`[
		{"id":"btc-bitcoin","symbol":"BTC","quotes":{"USD":{"price":150000}}},
		{"id":"ltc-litecoin","symbol":"LTC","quotes":{"USD":{"price":0.5}}},
		{"id":"dcr-decred","symbol":"DCR","quotes":{"USD":{"price":15}}},
		{"id":"ltc-litecoin-token","symbol":"LTC","quotes":{"USD":{"price":0.01}}}
	]`)
	now := time.Now()
	for i := range 2 {
		mgr.refreshRates(t.Context(), now.Add(time.Duration(i)*time.Hour))
		if tk := mgr.RateSource.GetTicker(values.LTCUSDTMarket); tk == nil || tk.LastTradePrice != 0.5 {
			t.Errorf("refresh %d: LTC %+v, want 0.5", i+1, tk)
		}
		if tk := mgr.RateSource.GetTicker(values.BTCUSDTMarket); tk == nil || tk.LastTradePrice != 150000 {
			t.Errorf("refresh %d: BTC %+v, want 150000", i+1, tk)
		}
		if tk := mgr.RateSource.GetTicker(values.DCRUSDTMarket); tk != nil {
			t.Errorf("refresh %d: VAR's market has a rate: %+v", i+1, tk)
		}
	}
}
