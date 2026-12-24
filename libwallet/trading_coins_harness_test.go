//go:build harness && !android && !ios

package libwallet

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestCoinPageSend, for BTC and LTC (screens.md step 3): a deposit to a new
// Receive address shows in Info and in Transactions, and one to the address
// Info shows arrives too; a send of all of it,
// the fee taken from the amount, leaves no balance and lifts the reset's
// refusal for that coin's balance. A send with no startup passphrase, or a
// wrong one, is refused.
func TestCoinPageSend(t *testing.T) {
	h := newTradingHarness(t)
	h.ltcSynced(t)
	coins := h.mgr.TradingCoins()
	if !slices.Equal(coins, []string{"BTC", "LTC"}) {
		t.Fatalf("coins %v, want [BTC LTC]", coins)
	}
	for _, coin := range coins {
		chain := strings.ToLower(coin)
		w, err := h.mgr.TradingCoinWallet(coin)
		if err != nil {
			t.Fatalf("%s: %v", coin, err)
		}
		if w.Address == "" || w.Total() != 0 {
			t.Fatalf("%s before the deposit: %+v, want an address and no balance", coin, w)
		}
		next, err := h.mgr.TradingCoinNextAddress(coin)
		if err != nil || next == w.Address {
			t.Fatalf("%s: next address %q, %v; want a new one", coin, next, err)
		}
		nativeCtl(t, chain, "alpha", "sendtoaddress", next, "0.1")
		nativeCtl(t, chain, "mine-alpha", "1")
		const deposit uint64 = 1e7
		// Synced too: the reset check waits on a wallet syncing the block.
		waitFor(t, coin+" deposit in Info, synced", nativeCredit, func() bool {
			w, err = h.mgr.TradingCoinWallet(coin)
			return err == nil && w.Available == deposit && w.Synced
		})
		if w.Total() != deposit {
			t.Errorf("%s: total %d, want %d", coin, w.Total(), deposit)
		}
		txs, err := h.mgr.TradingCoinTxs(coin, 20, "")
		if err != nil || len(txs) != 1 || !txs[0].Received || txs[0].Atoms != deposit {
			t.Errorf("%s: transactions %+v, %v; want the deposit, received", coin, txs, err)
		}

		// The address Info and Receive show is this coin's, and takes a deposit.
		id := map[string]uint32{"BTC": btc.BipID, "LTC": ltc.BipID}[coin]
		if own := h.core.WalletState(id).Address; w.Address != own {
			t.Fatalf("%s: Info's address %q, want the wallet's %q", coin, w.Address, own)
		}
		const second uint64 = 5e6
		nativeCtl(t, chain, "alpha", "sendtoaddress", w.Address, "0.05")
		nativeCtl(t, chain, "mine-alpha", "1")
		waitFor(t, coin+" deposit to Info's address, synced", nativeCredit, func() bool {
			w, err = h.mgr.TradingCoinWallet(coin)
			return err == nil && w.Available == deposit+second && w.Synced
		})
		if b := resetRefusal(t, h, coin+" balance"); !slices.ContainsFunc(b.Balances, func(c TradingCoin) bool { return c.Symbol == coin }) {
			t.Errorf("%s balance: refusal %+v does not name it", coin, b)
		}

		dest := strings.TrimSpace(nativeCtl(t, chain, "alpha", "getnewaddress"))
		fee, valid, err := h.mgr.TradingCoinSendFee(coin, dest, w.Available, true)
		if err != nil || !valid || fee == 0 || fee >= deposit {
			t.Fatalf("%s: fee of all of it %d, valid %v, %v", coin, fee, valid, err)
		}
		// An amount the fee takes all of, or a dust one, is refused: core
		// would send an output below zero, or dust.
		if _, _, err := h.mgr.TradingCoinSendFee(coin, dest, fee, true); !errors.Is(err, ErrTradingAmountTooSmall) {
			t.Errorf("%s: fee of %d, the fee taken from it: %v, want too small", coin, fee, err)
		}
		for _, c := range []struct {
			atoms    uint64
			subtract bool
		}{{fee, true}, {100, false}} {
			if _, err := h.mgr.TradingCoinSend(coin, dest, c.atoms, c.subtract, hStartup); !errors.Is(err, ErrTradingAmountTooSmall) {
				t.Errorf("%s: send of %d, subtract %v: %v, want too small", coin, c.atoms, c.subtract, err)
			}
		}
		if _, err := h.mgr.TradingCoinSend(coin, "not an address", w.Available, true, hStartup); err == nil || err.Error() != utils.ErrInvalidAddress {
			t.Errorf("%s: send to a bad address: %v, want it invalid", coin, err)
		}
		if _, err := h.mgr.TradingCoinSend(coin, dest, w.Available, true, ""); !errors.Is(err, ErrStartupPassphraseRequired) {
			t.Errorf("%s: send with no startup passphrase: %v, want refused", coin, err)
		}
		if _, err := h.mgr.TradingCoinSend(coin, dest, w.Available, true, "wrong"); err == nil {
			t.Errorf("%s: send with a wrong startup passphrase passed", coin)
		}
		txid, err := h.mgr.TradingCoinSend(coin, dest, w.Available, true, hStartup)
		if err != nil || txid == "" {
			t.Fatalf("%s: send of all of it: %q, %v", coin, txid, err)
		}
		nativeCtl(t, chain, "mine-alpha", "1")
		waitFor(t, coin+" empty after the send, synced", time.Minute, func() bool {
			w, err = h.mgr.TradingCoinWallet(coin)
			return err == nil && w.Total() == 0 && w.Synced
		})
		// Pages of one: the send, then the second deposit, then the first.
		if p1, err := h.mgr.TradingCoinTxs(coin, 1, ""); err != nil || len(p1) != 1 || p1[0].ID != txid || p1[0].Received {
			t.Errorf("%s: first page of one %+v, %v; want the send", coin, p1, err)
		}
		p2, err := h.mgr.TradingCoinTxs(coin, 1, txid)
		if err != nil || len(p2) != 1 || !p2[0].Received || p2[0].Atoms != second {
			t.Fatalf("%s: page after the send %+v, %v; want the second deposit alone", coin, p2, err)
		}
		if p3, err := h.mgr.TradingCoinTxs(coin, 1, p2[0].ID); err != nil || len(p3) != 1 || !p3[0].Received || p3[0].Atoms != deposit {
			t.Errorf("%s: page after the second deposit %+v, %v; want the first deposit alone", coin, p3, err)
		}
		var dust []TradingCoin
		waitFor(t, "after the "+coin+" send: reset check past the sync wait", time.Minute, func() bool {
			dust, err = h.mgr.CheckTradingReset(hStartup)
			return !errors.Is(err, ErrTradingTurningOn)
		})
		if err != nil || len(dust) != 0 {
			t.Errorf("after the %s send: reset check %v, %v; want it passing", coin, dust, err)
		}
	}
}

// resetRefusal is the reset check's refusal, once it no longer answers that a
// native wallet is still syncing: either coin's wallet may lag a block.
func resetRefusal(t *testing.T, h *tradingHarness, what string) *TradingResetBlockedError {
	t.Helper()
	var err error
	waitFor(t, what+": reset check past the sync wait", time.Minute, func() bool {
		_, err = h.mgr.CheckTradingReset(hStartup)
		return !errors.Is(err, ErrTradingTurningOn)
	})
	var b *TradingResetBlockedError
	if !errors.As(err, &b) {
		t.Fatalf("%s: check %v, want a refusal", what, err)
	}
	return b
}
