//go:build !android && !ios

package libwallet

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
)

// TestTradingCoinsNoCore: with no DEX client running, the pages are every
// coin a turn-on creates a wallet for, and each read says trading is not
// running; a coin not among them is refused.
func TestTradingCoinsNoCore(t *testing.T) {
	mgr := &AssetsManager{}
	if got := mgr.TradingCoins(); !slices.Equal(got, []string{"BTC", "LTC"}) {
		t.Errorf("no core: coins %v, want [BTC LTC]", got)
	}
	if mgr.TradingRunning() {
		t.Error("no core: running")
	}
	// A read reaching for core panics with none: the panic is its error.
	try := func(f func() error) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return f()
	}
	if err := try(func() error { _, err := mgr.TradingCoinWallet("BTC"); return err }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: wallet read %v, want not running", err)
	}
	if err := try(func() error { _, err := mgr.TradingCoinSend("BTC", "addr", 1, false, "pass"); return err }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: send %v, want not running", err)
	}
	if err := try(func() error { _, err := mgr.TradingCoinWallet("VAR"); return err }); !errors.Is(err, ErrTradingNotAvailable) {
		t.Errorf("VAR: wallet read %v, want refused", err)
	}
}

// TestTradingCoinsBusy: a DEX client busy starting or stopping holds its
// lock; the pages do not wait on it and read it as not running.
func TestTradingCoinsBusy(t *testing.T) {
	mgr := &AssetsManager{}
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	done := make(chan bool, 1)
	go func() { done <- mgr.TradingRunning() }()
	select {
	case running := <-done:
		if running {
			t.Fatal("busy client: running")
		}
	case <-time.After(time.Second):
		t.Fatal("TradingRunning waits on a busy DEX client")
	}
}

// TestCoinTxs: core's kinds that bring coins in read as received, the rest as
// sent; an unmined one has no time; the page's reference transaction, which
// core lists first, is left out.
func TestCoinTxs(t *testing.T) {
	in := []*asset.WalletTransaction{
		{ID: "ref", Type: asset.Send},
		{ID: "recv", Type: asset.Receive, Amount: 5, BlockNumber: 10, Timestamp: 1_700_000_000},
		{ID: "redeem", Type: asset.Redeem},
		{ID: "refund", Type: asset.Refund},
		{ID: "bondrefund", Type: asset.RedeemBond},
		{ID: "swap", Type: asset.Swap},
		{ID: "bond", Type: asset.CreateBond},
		{ID: "send", Type: asset.Send, Timestamp: 1_700_000_000}, // unmined
	}
	if tx := coinTxs([]*asset.WalletTransaction{{ID: "mined", BlockNumber: 10}}, ""); !tx[0].Time.IsZero() {
		t.Errorf("mined with no time: time %v", tx[0].Time)
	}
	got := coinTxs(in, "ref")
	var ids []string
	for _, tx := range got {
		ids = append(ids, tx.ID)
		want := tx.ID == "recv" || tx.ID == "redeem" || tx.ID == "refund" || tx.ID == "bondrefund"
		if tx.Received != want {
			t.Errorf("%s: received %v, want %v", tx.ID, tx.Received, want)
		}
	}
	if want := []string{"recv", "redeem", "refund", "bondrefund", "swap", "bond", "send"}; !slices.Equal(ids, want) {
		t.Errorf("ids %v, want %v", ids, want)
	}
	if got[0].Atoms != 5 || got[0].Time != time.Unix(1_700_000_000, 0) {
		t.Errorf("recv: %+v", got[0])
	}
	if !got[len(got)-1].Time.IsZero() {
		t.Errorf("unmined send has time %v", got[len(got)-1].Time)
	}
	if first := coinTxs(in, ""); len(first) != len(in) {
		t.Errorf("first page: %d of %d", len(first), len(in))
	}
}

// TestCoinWalletTotal: the total adds core's balance parts; OrderLocked and
// BondReserves are inside Locked, so not added again.
func TestCoinWalletTotal(t *testing.T) {
	w := CoinWallet{Available: 1, Immature: 2, Locked: 4, OrderLocked: 3, BondReserves: 1, ContractLocked: 8, BondLocked: 16}
	if got := w.Total(); got != 31 {
		t.Errorf("total %d, want 31", got)
	}
}

// TestSendRefusal: core's BTC and LTC wallets would send, with the fee taken
// from the amount, an output below zero when the fee is as large as the
// amount; the send is refused then, and on the estimate's dust refusal.
func TestSendRefusal(t *testing.T) {
	other := errors.New("insufficient funds")
	for _, c := range []struct {
		name         string
		atoms, fee   uint64
		subtract     bool
		estErr, want error
	}{
		{"fee below the amount", 1000, 999, true, nil, nil},
		{"fee as large as the amount", 1000, 1000, true, nil, ErrTradingAmountTooSmall},
		{"fee above the amount", 500, 2000, true, nil, ErrTradingAmountTooSmall},
		{"fee on top", 500, 2000, false, nil, nil},
		{"dust", 100, 0, false, errors.New("output value is dust"), ErrTradingAmountTooSmall},
		{"another estimate error", 100, 0, false, other, other},
	} {
		if got := sendRefusal(c.atoms, c.fee, c.subtract, c.estErr); !errors.Is(got, c.want) || (c.want == nil) != (got == nil) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCoreRefusal: core's refusals of an amount too small to send, from the
// estimate or from Send (dust after the fee, or a fee that takes it all),
// read as ErrTradingAmountTooSmall; any other error passes through.
func TestCoreRefusal(t *testing.T) {
	other := errors.New("insufficient funds")
	dustPath := errors.New("open /Users/dustin/btc: permission denied")
	peerReject := errors.New("sendrawtx error: unmatched backend error: rejected by 1.2.3.4:19335: output is dust, raw tx: 0100")
	peerFunds := errors.New("sendrawtx error: rejected by 1.2.3.4:19335: not enough to cover requested funds, raw tx: 0100")
	feeFloor := errors.New("not enough funds to cover minimum fee rate. 0.00000100 < 0.00000200, raw tx: 0100")
	utxoErr := errors.New("error funding transaction: error getting spendable utxos: connection refused")
	for _, c := range []struct {
		err, want error
	}{
		{errors.New("output value is dust"), ErrTradingAmountTooSmall},
		{errors.New("output value 300 is dust"), ErrTradingAmountTooSmall},
		{errors.New("fees of 500 leave nothing of 400 to send"), ErrTradingAmountTooSmall},
		{other, other},
		{dustPath, dustPath},
		{peerReject, peerReject},
		{errors.New("not enough to cover requested funds. 1000 available in 1 UTXOs"), ErrTradingInsufficientFunds},
		{fmt.Errorf("error funding transaction: %w", asset.ErrInsufficientBalance), ErrTradingInsufficientFunds},
		{peerFunds, peerFunds},
		{feeFloor, feeFloor},
		{utxoErr, utxoErr},
		{nil, nil},
	} {
		if got := coreRefusal(c.err); !errors.Is(got, c.want) || (c.want == nil) != (got == nil) {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
}

// TestTradingCoinsRunning: with core running, the pages are the coins core
// holds a wallet for: only BTC with no LTC wallet, as with a server listing
// only VAR/BTC.
func TestTradingCoinsRunning(t *testing.T) {
	only := func(sym string) func(uint32) *core.WalletState {
		return func(id uint32) *core.WalletState {
			if coinSymbol(id) == sym {
				return &core.WalletState{}
			}
			return nil
		}
	}
	if got := tradingCoins(only("BTC")); !slices.Equal(got, []string{"BTC"}) {
		t.Errorf("BTC wallet alone: coins %v, want [BTC]", got)
	}
	if got := tradingCoins(only("LTC")); !slices.Equal(got, []string{"LTC"}) {
		t.Errorf("LTC wallet alone: coins %v, want [LTC]", got)
	}
}

// TestCoinWallet: each part of core's balance and sync lands in its own
// field; a wallet core does not hold is not running and its balance is not
// read; a balance core has not read leaves the wallet's parts at zero.
func TestCoinWallet(t *testing.T) {
	st := &core.WalletState{Synced: true, Address: "addr", SyncStatus: &asset.SyncStatus{Blocks: 90, TargetHeight: 100}}
	bal := &core.WalletBalance{
		Balance:     &db.Balance{Balance: asset.Balance{Available: 1, Immature: 2, Locked: 4, BondReserves: 8}},
		OrderLocked: 16, ContractLocked: 32, BondLocked: 64,
	}
	w, err := coinWallet("BTC", st, func() (*core.WalletBalance, error) { return bal, nil })
	want := CoinWallet{Symbol: "BTC", Available: 1, Immature: 2, Locked: 4, BondReserves: 8, OrderLocked: 16,
		ContractLocked: 32, BondLocked: 64, Synced: true, Blocks: 90, TargetHeight: 100, Address: "addr"}
	if err != nil || *w != want {
		t.Errorf("wallet %+v, %v; want %+v", w, err, want)
	}
	read := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		_, err = coinWallet("BTC", nil, func() (*core.WalletBalance, error) { read = true; return bal, nil })
	}()
	if !errors.Is(err, ErrTradingNotRunning) || read {
		t.Errorf("no wallet: %v, balance read %v; want not running, unread", err, read)
	}
	other := errors.New("balance error")
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		_, err = coinWallet("BTC", st, func() (*core.WalletBalance, error) { return nil, other })
	}()
	if !errors.Is(err, other) {
		t.Errorf("balance error: %v, want it", err)
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		w, err = coinWallet("BTC", &core.WalletState{}, func() (*core.WalletBalance, error) { return &core.WalletBalance{OrderLocked: 3}, nil })
	}()
	if err != nil || *w != (CoinWallet{Symbol: "BTC", OrderLocked: 3}) {
		t.Errorf("no balance read, no sync status: %+v, %v", w, err)
	}
}

// TestCoinTxPage: a page after a transaction asks core for one more, starting
// at that transaction, which is left out.
func TestCoinTxPage(t *testing.T) {
	all := []*asset.WalletTransaction{{ID: "c"}, {ID: "b"}, {ID: "a"}} // newest first
	history := func(n int, ref *string) ([]*asset.WalletTransaction, error) {
		start := 0
		if ref != nil {
			start = slices.IndexFunc(all, func(tx *asset.WalletTransaction) bool { return tx.ID == *ref })
		}
		return all[start:min(start+n, len(all))], nil
	}
	for _, c := range []struct {
		n      int
		before string
		want   []string
	}{{1, "", []string{"c"}}, {1, "c", []string{"b"}}, {1, "b", []string{"a"}}, {2, "c", []string{"b", "a"}}, {5, "a", nil}} {
		txs, err := coinTxPage(history, c.n, c.before)
		var ids []string
		for _, tx := range txs {
			ids = append(ids, tx.ID)
		}
		if err != nil || !slices.Equal(ids, c.want) {
			t.Errorf("%d after %q: %v, %v; want %v", c.n, c.before, ids, err, c.want)
		}
	}
}
