package libwallet

import (
	"context"
	"sync"
	"time"

	"decred.org/dcrdex/dex/dexnet"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
)

const (
	rateRefresh = time.Hour
	rateRetry   = 5 * time.Minute // after a failed refresh
	rateTimeout = 30 * time.Second
	// rateExpiry: one failed refresh is let pass.
	rateExpiry = 2 * time.Hour
	// rateReplyLimit: the reply unpacked to 1.7 MB in December 2026.
	rateReplyLimit = 4 << 20
	// rateMax is above any price a coin here can have.
	rateMax = 1e9

	hideUSDValueKey = "hide_usd_value"
)

// Tests set these.
var (
	coinpaprikaURL = "https://api.coinpaprika.com/v1/tickers"
	// rateCheck is how soon the loop sees trading or "Show USD value" turned
	// on.
	rateCheck = 10 * time.Second
)

// coinpaprikaIDs are the coins with a USD rate, a coin a row. By id: other
// tokens share their symbols. VAR has none, and its wallets' DCR market is
// not Decred's price.
var coinpaprikaIDs = map[string]values.Market{
	"btc-bitcoin":  values.BTCUSDTMarket,
	"ltc-litecoin": values.LTCUSDTMarket,
}

// Ticker is a coin's USD rate.
type Ticker struct {
	LastTradePrice float64
	Fetched        time.Time // wall clock only, so that its age counts sleep
}

// rateSource holds Coinpaprika's USD rates, as the last refresh that had each
// left them.
type rateSource struct {
	lastTry time.Time // set back after a failed one, so that the next comes sooner

	mu      sync.RWMutex
	tickers map[values.Market]Ticker
}

// Ready is whether any rate is known.
func (s *rateSource) Ready() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tickers) > 0
}

// GetTicker is the market's last rate, of any age, or nil. It makes no
// request.
func (s *rateSource) GetTicker(market values.Market) *Ticker {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if t, ok := s.tickers[market]; ok {
		return &t
	}
	return nil
}

// refreshRates asks Coinpaprika for the rates, an hour after the last reply or
// 5 minutes after a failed try, and only on mainnet with trading and "Show USD
// value" on. It is the only place that makes the request. Only one goroutine
// may call it.
func (mgr *AssetsManager) refreshRates(ctx context.Context, now time.Time) {
	s := &mgr.RateSource
	now = now.Round(0)
	if mgr.NetType() != utils.Mainnet || !mgr.ShowUSDValue() || mgr.TradingWalletID() == -1 {
		return
	}
	if now.Sub(s.lastTry).Abs() < rateRefresh { // Abs: a clock set back does not stop it
		return
	}
	s.lastTry = now
	var coins []struct {
		ID     string `json:"id"`
		Quotes struct {
			USD struct {
				Price float64 `json:"price"`
			} `json:"USD"`
		} `json:"quotes"`
	}
	ctx, cancel := context.WithTimeout(ctx, rateTimeout)
	defer cancel()
	if err := dexnet.Get(ctx, coinpaprikaURL, &coins, dexnet.WithSizeLimit(rateReplyLimit)); err != nil {
		log.Errorf("Fetching USD rates from Coinpaprika: %.200s", err) // it can quote the reply
		s.lastTry = now.Add(rateRetry - rateRefresh)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tickers == nil {
		s.tickers = make(map[values.Market]Ticker)
	}
	for _, c := range coins {
		if market, ok := coinpaprikaIDs[c.ID]; ok && c.Quotes.USD.Price > 0 && c.Quotes.USD.Price < rateMax {
			s.tickers[market] = Ticker{LastTradePrice: c.Quotes.USD.Price, Fetched: now}
		}
	}
}

// startRates runs the refresh loop until the manager shuts down.
func (mgr *AssetsManager) startRates() {
	ctx, cancel := context.WithCancel(context.Background())
	mgr.cancelFuncs = append(mgr.cancelFuncs, cancel)
	go func() {
		tick := time.NewTicker(rateCheck)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				mgr.refreshRates(ctx, now)
			}
		}
	}()
}

// ShowUSDValue is whether the trading screens show USD figures, and so
// whether Coinpaprika is asked for the rates. On by default.
func (mgr *AssetsManager) ShowUSDValue() bool {
	var hide bool
	mgr.ReadAppConfigValue(hideUSDValueKey, &hide)
	return !hide
}

// SetShowUSDValue turns the trading screens' USD figures on or off.
func (mgr *AssetsManager) SetShowUSDValue(show bool) {
	mgr.SaveAppConfigValue(hideUSDValueKey, !show)
}

// TradingUSDRate is the coin's USD rate for the trading screens, 0 with none
// or an old one. show is false with "Show USD value" off and off mainnet,
// whose prices the rates are.
func (mgr *AssetsManager) TradingUSDRate(symbol string) (rate float64, show bool) {
	return mgr.usdRate(symbol, time.Now())
}

func (mgr *AssetsManager) usdRate(symbol string, now time.Time) (rate float64, show bool) {
	if mgr.NetType() != utils.Mainnet || !mgr.ShowUSDValue() {
		return 0, false
	}
	t := mgr.RateSource.GetTicker(values.NewMarket(symbol, "USDT"))
	if t == nil || now.Round(0).Sub(t.Fetched).Abs() > rateExpiry {
		return 0, true
	}
	return t.LastTradePrice, true
}
