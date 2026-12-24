//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"context"
	"decred.org/dcrdex/dex/config"
	"decred.org/dcrdex/dex/order"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/decred/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	"decred.org/dcrdex/dex"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"go.etcd.io/bbolt"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const hSpend, hStartup = "spending pass", "startup pass"

// varCtl runs one of the VAR harness's ctl scripts.
func varCtl(t *testing.T, script string, args ...string) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	cmd := exec.Command(filepath.Join(home, "dextest", "var", "harness-ctl", script), args...)
	cmd.Dir = filepath.Dir(cmd.Path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", script, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func mineVAR(t *testing.T, n int) { varCtl(t, "mine-alpha", strconv.Itoa(n)) }

// tradingHarness is a simnet Skarb with one wallet synced to the VAR harness
// and trading turned on with it.
type tradingHarness struct {
	mgr  *AssetsManager
	w    *dcr.Asset
	acct uint32
	core *core.Core
}

// newSyncedWallet adds a wallet synced to the VAR harness to mgr.
func newSyncedWallet(t *testing.T, mgr *AssetsManager, name string) *dcr.Asset {
	t.Helper()
	a, err := mgr.CreateNewDCRWallet(name, hSpend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)
	// The VAR harness's alpha and beta nodes.
	w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, name+" sync", time.Minute, w.IsSynced)
	return w
}

// shutDown holds the managers shutdown has shut down: a second Shutdown
// blocks.
var shutDown sync.Map

// shutdown shuts mgr down once, whoever calls it first: a test or its cleanup.
func shutdown(mgr *AssetsManager) {
	if _, done := shutDown.LoadOrStore(mgr, true); !done {
		mgr.Shutdown()
	}
}

// freshTips mines a block on the BTC or LTC harness whose tip is nearly a
// day old: neutrino counts a chain whose newest header is over 24 hours old
// as not current and fetches no filter headers, so the DEX's wallet for it
// never syncs, and the tests mine those chains only now and then.
func freshTips(t *testing.T) {
	t.Helper()
	for _, chain := range []string{"btc", "ltc"} {
		var hdr struct{ Time int64 }
		raw := nativeCtl(t, chain, "alpha", "getblockheader", nativeCtl(t, chain, "alpha", "getbestblockhash"))
		if err := json.Unmarshal([]byte(raw), &hdr); err != nil {
			t.Fatalf("%s tip header %q: %v", chain, raw, err)
		}
		if time.Since(time.Unix(hdr.Time, 0)) > 23*time.Hour {
			nativeCtl(t, chain, "mine-alpha", "1")
		}
	}
}

func newHarnessManager(t *testing.T) *AssetsManager {
	t.Helper()
	freshTips(t)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.SetStartupPassphrase(hStartup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	return mgr
}

func newTradingHarness(t *testing.T) *tradingHarness {
	t.Helper()
	mgr := newHarnessManager(t)
	return turnOnHarness(t, mgr, newSyncedWallet(t, mgr, "w"))
}

// turnOnHarness turns trading on in mgr with w.
func turnOnHarness(t *testing.T, mgr *AssetsManager, w *dcr.Asset) *tradingHarness {
	t.Helper()
	var stagesMu sync.Mutex
	var stages []string
	var recordErr error // core's record at the first sync report
	err := mgr.TurnOnTrading(w.GetWalletID(), hSpend, hStartup, func(p TradingProgress) {
		stagesMu.Lock()
		defer stagesMu.Unlock()
		if p.Stage == TradingStageSync && !slices.Contains(stages, TradingStageSync) {
			mgr.dex.mu.Lock()
			c := mgr.dex.core
			mgr.dex.mu.Unlock()
			_, recordErr = c.Exchange(vardexHosts[utils.Simulation])
		}
		stages = append(stages, p.Stage)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Markets has pairs and prices while the wallets sync.
	if recordErr != nil {
		t.Errorf("turn-on: no VARDEX record while the wallets synced: %v", recordErr)
	}
	// The turn-on reports core's login as the start does.
	stagesMu.Lock()
	got := strings.Join(stages, ",")
	stagesMu.Unlock()
	if !strings.HasPrefix(got, TradingStageLogin+","+TradingStageCredentials) {
		t.Errorf("turn-on stages %q", got)
	}
	h := &tradingHarness{mgr: mgr, w: w, core: mgr.dex.core}
	h.acct = uint32(w.ReadInt32ConfigValueForKey(tradingAccountKey, -1))
	for _, id := range []uint32{mon.BipID, btc.BipID} {
		waitFor(t, fmt.Sprintf("DEX %d wallet sync", id), 2*time.Minute, func() bool {
			s := h.core.WalletState(id)
			return s != nil && s.Synced
		})
	}
	return h
}

// cancelBooked cancels an order and waits until core no longer has it
// booked: a core stopped first leaves the cancel's preimage request
// unanswered, and the server keeps the order booked until its disconnect
// timeout, about a minute, for the tests after it to match against. A
// cancel placed in the order's own epoch can miss it, so the cancel is sent
// again while the order stays; it fails, harmlessly, for an order already off
// the book or one a cancel still waits on.
func cancelBooked(t *testing.T, c *core.Core, id dex.Bytes) {
	t.Helper()
	var cancelErr error
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		o, err := c.Order(id)
		if err == nil && o.Status > order.OrderStatusBooked {
			return
		}
		cancelErr = c.Cancel(id)
		if time.Now().After(deadline) {
			t.Errorf("order %s still booked two minutes after its cancel (cancel: %v; order: %v)", id, cancelErr, err)
			return
		}
	}
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// fund sends amt VAR from the harness's alpha wallet to the trading account,
// with the given expiry (0: none), mines a block and waits for the trading
// account to hold it. It returns the output's outpoint as txid:vout.
func (h *tradingHarness) fund(t *testing.T, amt float64, expiry int64) string {
	t.Helper()
	addr, err := h.w.CurrentAddress(int32(h.acct))
	if err != nil {
		t.Fatal(err)
	}
	var utxos []struct {
		Txid     string  `json:"txid"`
		Vout     uint32  `json:"vout"`
		Tree     int8    `json:"tree"`
		Amount   float64 `json:"amount,string"`
		CoinType uint8   `json:"cointype"`
	}
	if err := json.Unmarshal([]byte(varCtl(t, "alpha", "listunspent", "1", "9999999", "[]", "default")), &utxos); err != nil {
		t.Fatal(err)
	}
	const fee = 0.001
	in := -1
	for i, u := range utxos {
		if u.Tree == 0 && u.CoinType == 0 && u.Amount >= amt+fee+1 { // VAR: alpha also holds SKA1
			in = i
			break
		}
	}
	if in < 0 {
		t.Fatalf("alpha has no regular VAR output over %v VAR", amt+fee+1)
	}
	u := utxos[in]
	change := varCtl(t, "alpha", "getnewaddress")
	inputs, _ := json.Marshal([]map[string]any{{"txid": u.Txid, "vout": u.Vout, "tree": u.Tree, "amount": u.Amount}})
	outs, _ := json.Marshal(map[string]string{
		addr:   strconv.FormatFloat(amt, 'f', 8, 64),
		change: strconv.FormatFloat(u.Amount-amt-fee, 'f', 8, 64),
	})
	raw := varCtl(t, "alpha", "createrawtransaction", string(inputs), string(outs), "0", strconv.FormatInt(expiry, 10))
	var signed struct {
		Hex      string `json:"hex"`
		Complete bool   `json:"complete"`
	}
	if err := json.Unmarshal([]byte(varCtl(t, "alpha", "signrawtransaction", raw)), &signed); err != nil || !signed.Complete {
		t.Fatalf("signing: %v, complete %v", err, signed.Complete)
	}
	txid := varCtl(t, "alpha", "sendrawtransaction", signed.Hex)
	mineVAR(t, 1)

	vout := -1
	var dec struct {
		Expiry uint32 `json:"expiry"`
		Vout   []struct {
			N            int `json:"n"`
			ScriptPubKey struct {
				Addresses []string `json:"addresses"`
			} `json:"scriptPubKey"`
		} `json:"vout"`
	}
	if err := json.Unmarshal([]byte(varCtl(t, "alpha", "decoderawtransaction", signed.Hex)), &dec); err != nil {
		t.Fatal(err)
	}
	if int64(dec.Expiry) != expiry {
		t.Fatalf("tx expiry %d, want %d", dec.Expiry, expiry)
	}
	for _, o := range dec.Vout {
		if len(o.ScriptPubKey.Addresses) == 1 && o.ScriptPubKey.Addresses[0] == addr {
			vout = o.N
		}
	}
	if vout < 0 {
		t.Fatal("no output to the trading account")
	}
	op := fmt.Sprintf("%s:%d", txid, vout)
	waitFor(t, "trading account to see "+op, time.Minute, func() bool { return h.ownsOutpoint(op) })
	return op
}

// ownsOutpoint is whether the trading wallet holds op's transaction.
func (h *tradingHarness) ownsOutpoint(op string) bool {
	txid, _, _ := strings.Cut(op, ":")
	hash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return false
	}
	txs, _, err := h.w.Internal().DCR.GetTransactionsByHashes(context.Background(), []*chainhash.Hash{hash})
	return err == nil && len(txs) == 1
}

// TestOrderSkipsExpiryOutput is item 11's order test: the trading wallet
// receives a transaction with an expiry; an order placed within coinbase
// maturity is not funded from its output: it is funded from other coins or
// refused.
func TestOrderSkipsExpiryOutput(t *testing.T) {
	h := newTradingHarness(t)
	appPW := []byte(hStartup)
	host := vardexHosts[utils.Simulation]

	xc, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	ba := xc.BondAssets["var"]
	if ba == nil {
		t.Fatal("server has no VAR bond asset")
	}
	// Just enough for the bond and its fee, so its change cannot fund a lot.
	h.fund(t, float64(ba.Amt)/1e8+0.01, 0)
	assetID := uint32(mon.BipID)
	if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: appPW, Asset: &assetID, Bond: ba.Amt}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		x, err := h.core.Exchange(host)
		if err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		mineVAR(t, 1)
		time.Sleep(2 * time.Second)
		return false
	})

	height, _ := strconv.ParseInt(varCtl(t, "alpha", "getblockcount"), 10, 64)
	expiring := h.fund(t, 5, height+200)
	plain := h.fund(t, 2.5, 0) // a lot and the bond reserve: core funds it through a split

	order := func(lots uint64) (*core.Order, error) {
		return h.core.Trade(appPW, &core.TradeForm{
			Host: host, IsLimit: true, Sell: true,
			Base: mon.BipID, Quote: btc.BipID,
			Qty: lots * 1e8, Rate: 1_000_000,
		})
	}
	// spent lists the coins an order takes: its funding coins and, since core
	// may fund it through a split transaction, their transactions' inputs.
	spent := func(o *core.Order) map[string]bool {
		t.Helper()
		ops := map[string]bool{}
		for _, c := range o.FundingCoins {
			ops[c.StringID] = true
			txid, _, _ := strings.Cut(c.StringID, ":")
			hash, err := chainhash.NewHashFromStr(txid)
			if err != nil {
				t.Fatal(err)
			}
			txs, _, err := h.w.Internal().DCR.GetTransactionsByHashes(context.Background(), []*chainhash.Hash{hash})
			if err != nil || len(txs) != 1 {
				t.Fatalf("funding coin %s's tx: %v", c.StringID, err)
			}
			for _, in := range txs[0].TxIn {
				ops[in.PreviousOutPoint.Hash.String()+":"+strconv.Itoa(int(in.PreviousOutPoint.Index))] = true
			}
		}
		return ops
	}
	check := func(o *core.Order) map[string]bool {
		t.Helper()
		ops := spent(o)
		if ops[expiring] {
			t.Errorf("order %s funded from the expiry output %s", o.ID, expiring)
		}
		return ops
	}

	// One lot: the plain coin covers it.
	o, err := order(1)
	if err != nil {
		t.Fatalf("1-lot order: %v", err)
	}
	// Leave no order booked for a client that is gone.
	id := o.ID
	t.Cleanup(func() { cancelBooked(t, h.core, id) })
	if !check(o)[plain] {
		t.Errorf("1-lot order not funded from the plain coin %s", plain)
	}

	// Two lots: only the expiry output could fund them.
	o, err = order(2)
	if err == nil {
		id2 := o.ID
		t.Cleanup(func() { cancelBooked(t, h.core, id2) })
		check(o)
		t.Fatalf("2-lot order placed, funded by %d coins", len(o.FundingCoins))
	}
	t.Logf("2-lot order refused: %v", err)
}

// TestTurnOnResumes checks a turn-on cut short after core was initialized and
// before it had its VAR wallet: trading is still off, a turn-on with another
// wallet is refused, and one with the wallet core's seed came from finishes.
func TestTurnOnResumes(t *testing.T) {
	mgr := newHarnessManager(t)
	a := newSyncedWallet(t, mgr, "a")
	b := newSyncedWallet(t, mgr, "b")

	// The cut: core initialized from a's DEX app seed, nothing after.
	seed, err := mgr.DEXAppSeed(a.GetWalletID(), hSpend)
	if err != nil {
		t.Fatal(err)
	}
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient([]byte(hStartup), &seed); err != nil {
		t.Fatal(err)
	}
	if mgr.TradingWalletID() != -1 {
		t.Fatalf("trading on with core initialized and no VAR wallet")
	}

	if err := mgr.TurnOnTrading(b.GetWalletID(), hSpend, hStartup, nil); err != ErrTradingSetUp {
		t.Fatalf("turn-on with another wallet: %v, want %v", err, ErrTradingSetUp)
	}
	if mgr.TradingWalletID() != -1 || c.WalletState(mon.BipID) != nil {
		t.Fatalf("refused turn-on left trading wallet %d, VAR wallet %v", mgr.TradingWalletID(), c.WalletState(mon.BipID))
	}
	if mgr.dex.core != nil {
		t.Fatal("refused turn-on left core running")
	}

	if err := mgr.TurnOnTrading(a.GetWalletID(), hSpend, hStartup, nil); err != nil {
		t.Fatalf("resumed turn-on: %v", err)
	}
	c = mgr.dex.core
	if mgr.TradingWalletID() != a.GetWalletID() || c.WalletState(mon.BipID) == nil {
		t.Fatalf("resumed turn-on: trading wallet %d, VAR wallet %v", mgr.TradingWalletID(), c.WalletState(mon.BipID))
	}
	if err := mgr.TurnOnTrading(a.GetWalletID(), hSpend, hStartup, nil); err != ErrTradingSetUp {
		t.Fatalf("turn-on with trading on: %v, want %v", err, ErrTradingSetUp)
	}
}

// TestTurnOnRegisteredAfterBadWallet: with a VARDEX account registered, the
// trading wallet fails to load and is deleted, which turns trading off and
// keeps core's data. After a restart, core's start connects the account, and
// a turn-on with another wallet is refused as trading set up, while a wallet
// restored from the deleted one's seed turns trading on again: not with the
// server out of reach, as core then holds no config, and once it is back.
func TestTurnOnRegisteredAfterBadWallet(t *testing.T) {
	h := newTradingHarness(t)
	h.postBond(t)
	host := vardexHosts[utils.Simulation]
	x, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	acctID := x.AcctID
	id := h.w.GetWalletID()
	seed, err := h.w.DecryptSeed(hSpend)
	if err != nil {
		t.Fatal(err)
	}
	h.mgr.markWalletBad(h.w)
	if err := h.mgr.DeleteBadWallet(id); err != nil {
		t.Fatal(err)
	}
	if h.mgr.TradingWalletID() != -1 {
		t.Fatal("the bad trading wallet's delete left trading on")
	}
	shutdown(h.mgr)
	dir := filepath.Dir(h.mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}

	b := newSyncedWallet(t, mgr, "b")
	if err := mgr.TurnOnTrading(b.GetWalletID(), hSpend, hStartup, nil); !errors.Is(err, ErrTradingSetUp) {
		t.Fatalf("turn-on with another wallet, core holding a registered account: %v, want %v", err, ErrTradingSetUp)
	}

	r, err := mgr.RestoreDCRWallet("restored", seed, hSpend, sharedW.WordSeed33, sharedW.PassphraseTypePass)
	if err != nil {
		t.Fatal(err)
	}
	rw := r.(*dcr.Asset)
	rw.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := rw.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the restored wallet's sync", time.Minute, rw.IsSynced)

	// With the server out of reach, core's start still connects the account,
	// with no config: the turn-on fails as for a server out of reach.
	dexServer(t, false)
	// Refused as set up before the config is read: not a server out of reach.
	berr := mgr.TurnOnTrading(b.GetWalletID(), hSpend, hStartup, nil)
	err = mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, nil)
	dexServer(t, true)
	if !errors.Is(berr, ErrTradingSetUp) {
		t.Errorf("turn-on with another wallet, the server out of reach: %v, want %v", berr, ErrTradingSetUp)
	}
	if err == nil || !strings.Contains(err.Error(), "reading the VARDEX server's config") {
		t.Fatalf("turn-on with the server out of reach: %v, want the config read refused", err)
	}
	if mgr.TradingWalletID() != -1 {
		t.Fatal("turn-on with the server out of reach turned trading on")
	}

	// With a deadline: core logged out would block in the VAR wallet's
	// password update rather than fail.
	done := make(chan error, 1)
	go func() { done <- mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("turn-on with the wallet restored from the deleted one's seed: %v", err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("turn-on with the wallet restored from the deleted one's seed still running after 3 minutes")
	}
	if got := mgr.TradingWalletID(); got != rw.GetWalletID() {
		t.Errorf("after the restored wallet's turn-on: trading wallet %d, want %d", got, rw.GetWalletID())
	}
	// Core's data, with the account and its bond, kept through the refusals.
	if x, err := mgr.dex.core.Exchange(host); err != nil || x.AcctID != acctID {
		t.Errorf("after the restored wallet's turn-on: account %v (%v), want %s", x, err, acctID)
	}
}

// TestStartFinishesNativeWallets: a turn-on cut short at the BTC wallet's
// creation, after trading is marked on (a file where core keeps its BTC
// wallet). A start after a restart finishes the turn-on from the config of the
// view-only connection it stored: it creates the BTC and LTC wallets.
func TestStartFinishesNativeWallets(t *testing.T) {
	mgr := newHarnessManager(t)
	a := newSyncedWallet(t, mgr, "a")
	blocker := filepath.Join(mgr.dexDir(), "assetdb", "btc")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.TurnOnTrading(a.GetWalletID(), hSpend, hStartup, nil); err == nil || !strings.Contains(err.Error(), "btc wallet") {
		t.Fatalf("turn-on with core's BTC folder blocked: %v, want the BTC wallet's creation failing", err)
	}
	if mgr.TradingWalletID() != a.GetWalletID() {
		t.Fatalf("trading wallet %d after the cut, want %d: the cut must come after the mark", mgr.TradingWalletID(), a.GetWalletID())
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}

	shutdown(mgr)
	dir := filepath.Dir(mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint32{btc.BipID, ltc.BipID} {
		if mgr.dex.core.WalletState(id) == nil {
			t.Errorf("start after the cut: no %s wallet in core, want the turn-on finished", dex.BipIDSymbol(id))
		}
	}
}

// TestViewOnlyConnection: a turn-on gives core a view-only connection to the
// VARDEX server, with its markets, and no account; the trading account sends
// and the reset check passes with it. It stays through a restart, and a start
// whose core lost it adds it again.
func TestViewOnlyConnection(t *testing.T) {
	host := vardexHosts[utils.Simulation]
	h := newTradingHarness(t)
	viewOnly := func(h *tradingHarness, what string) {
		t.Helper()
		waitFor(t, what+": the view-only connection", time.Minute, func() bool {
			x, err := h.core.Exchange(host)
			// No AcctID check: a discovery that finds no account leaves the
			// key it tried on the record, view-only, until core restarts.
			return err == nil && x.ViewOnly && x.ConnectionStatus == comms.Connected && x.Markets["var_btc"] != nil
		})
	}
	viewOnly(h, "turned on")
	h.fund(t, 1, 0)
	h.settle(t)
	if _, err := h.send(t, 10_000_000, nil); err != nil {
		t.Errorf("send with a view-only connection: %v", err)
	}
	h.ltcSynced(t)
	if dust, err := h.mgr.CheckTradingReset(hStartup); err != nil || dust != nil {
		t.Errorf("reset check with a view-only connection: %v, %v", dust, err)
	}
	h = h.restart(t)
	viewOnly(h, "restarted")

	// A suspended account's bond, stored on the record by a discovery that
	// skipped that account: the check names it once core is restarted.
	shutdown(h.mgr)
	bdb, err := bolt.NewDB(filepath.Join(h.mgr.dexDir(), "dexc.db"), dex.Disabled, bolt.Opts{})
	if err != nil {
		t.Fatal(err)
	}
	bond := &db.Bond{AssetID: mon.BipID, CoinID: make([]byte, 36), Amount: 1e8, LockTime: uint64(time.Now().Add(24 * time.Hour).Unix()), Confirmed: true}
	if err := bdb.AddBond(host, bond); err != nil {
		t.Fatal(err)
	}
	bdb.(*bolt.BoltDB).Close()
	h = h.restart(t)
	viewOnly(h, "restarted with a bond")
	h.ltcSynced(t)
	if b := h.blocked(t, "a bond on the view-only record"); len(b.Bonds) != 1 || b.Bonds[0].Atoms != 1e8 || b.Disabled || b.Renewal {
		t.Errorf("a bond on the view-only record: %+v, want that bond, not disabled, no renewal", b)
	}

	// Core without it, as a turn-on with the server out of reach or by an
	// older build leaves it.
	shutdown(h.mgr)
	d, err := bbolt.Open(filepath.Join(h.mgr.dexDir(), "dexc.db"), 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	err = d.Update(func(tx *bbolt.Tx) error { return tx.Bucket([]byte("accounts")).DeleteBucket([]byte(host)) })
	if cerr := d.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	h = h.restart(t)
	viewOnly(h, "started with no connection stored")
}

// TestRefusedTurnOnLeavesNoBinding checks the case where core holds the first
// wallet's VAR wallet but trading is not marked on (the mark was lost): a
// turn-on with another wallet is refused, and the first wallet's turn-on then
// gives core a VAR wallet over the first wallet's trading account, not the
// other's.
func TestRefusedTurnOnLeavesNoBinding(t *testing.T) {
	mgr := newHarnessManager(t)
	a := newSyncedWallet(t, mgr, "a")
	b := newSyncedWallet(t, mgr, "b")
	if err := mgr.TurnOnTrading(a.GetWalletID(), hSpend, hStartup, nil); err != nil {
		t.Fatal(err)
	}
	// The mark lost, core restarted: core holds a's VAR wallet, trading off.
	mgr.appConfigDelete(tradingWalletKey)
	mgr.stopCore(false)
	// A spending passphrase change meanwhile: with trading off it leaves
	// core's stored password as it was, so the resumed turn-on must set it.
	const spend2 = "resumed spending pass"
	if err := mgr.ChangeSpendingPassphrase(a.GetWalletID(), hSpend, spend2, hStartup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}

	if err := mgr.TurnOnTrading(b.GetWalletID(), hSpend, hStartup, nil); err != ErrTradingSetUp {
		t.Fatalf("turn-on with another wallet: %v, want %v", err, ErrTradingSetUp)
	}
	if err := mgr.TurnOnTrading(a.GetWalletID(), spend2, hStartup, nil); err != nil {
		t.Fatalf("resumed turn-on: %v", err)
	}
	acct := uint32(a.ReadInt32ConfigValueForKey(tradingAccountKey, -1))
	if unlocked, _ := a.Internal().DCR.AccountUnlocked(context.Background(), acct); unlocked {
		if err := a.Internal().DCR.LockAccount(context.Background(), acct); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.dex.core.OpenWallet(mon.BipID, []byte(hStartup)); err != nil {
		t.Errorf("core unlocking the account after the resumed turn-on: %v", err)
	}
	addr, err := mgr.dex.core.NewDepositAddress(mon.BipID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := stdaddr.DecodeAddress(addr, utils.DCRSimnetParams)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := a.Internal().DCR.KnownAddress(ctx, decoded); err != nil {
		t.Errorf("core's VAR address %s is not the trading wallet's: %v", addr, err)
	}
	if _, err := b.Internal().DCR.KnownAddress(ctx, decoded); err == nil {
		t.Errorf("core's VAR address %s belongs to the refused wallet", addr)
	}
}

// TestLoginAtStart is the start with trading on: with an order placed and the
// startup passphrase changed, Skarb restarted. StartTrading, run before the
// wallet syncs as at a real start, logs in to the DEX with the new startup
// passphrase, reporting its stages, and unlocks each wallet core holds; core's
// VAR wallet is over the reopened trading wallet. The order's status is not
// checked: the server may revoke it while the restart keeps Skarb away. The restart is
// in-process, so the hand-over is checked by a deposit address, not assumed.
func TestLoginAtStart(t *testing.T) {
	freshTips(t) // its manager is not newHarnessManager's
	const newStartup = "new startup pass"
	dir := t.TempDir()
	open := func() *AssetsManager {
		mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
		if err != nil {
			t.Fatal(err)
		}
		return mgr
	}
	mgr := open()
	if err := mgr.SetStartupPassphrase(hStartup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	w := newSyncedWallet(t, mgr, "w")
	if err := mgr.TurnOnTrading(w.GetWalletID(), hSpend, hStartup, nil); err != nil {
		t.Fatal(err)
	}
	h := &tradingHarness{mgr: mgr, w: w, core: mgr.dex.core}
	h.acct = uint32(w.ReadInt32ConfigValueForKey(tradingAccountKey, -1))
	for _, id := range []uint32{mon.BipID, btc.BipID} {
		waitFor(t, fmt.Sprintf("DEX %d wallet sync", id), 2*time.Minute, func() bool {
			s := h.core.WalletState(id)
			return s != nil && s.Synced
		})
	}
	host := vardexHosts[utils.Simulation]
	xc, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	ba := xc.BondAssets["var"]
	h.fund(t, float64(ba.Amt)/1e8+0.01, 0)
	assetID := uint32(mon.BipID)
	if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: []byte(hStartup), Asset: &assetID, Bond: ba.Amt}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		x, err := h.core.Exchange(host)
		if err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		mineVAR(t, 1)
		time.Sleep(2 * time.Second)
		return false
	})
	h.fund(t, 2.5, 0)
	o, err := h.core.Trade([]byte(hStartup), &core.TradeForm{
		Host: host, IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	stopped := false // the first core: the restarted one's cleanup cancels after it
	first := h.core
	t.Cleanup(func() {
		if !stopped {
			cancelBooked(t, first, o.ID)
		}
	})
	if err := mgr.ChangeStartupPassphrase(hStartup, newStartup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	stopped = true
	mgr.Shutdown()

	// The restart.
	mgr = open()
	t.Cleanup(mgr.Shutdown)
	if err := mgr.OpenWallets(newStartup); err != nil {
		t.Fatal(err)
	}
	var stagesMu sync.Mutex
	var stages []string
	err = mgr.StartTrading(newStartup, func(p TradingProgress) {
		stagesMu.Lock()
		stages = append(stages, p.Stage)
		stagesMu.Unlock()
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	stagesMu.Lock()
	got := strings.Join(stages, ",")
	stagesMu.Unlock()
	if !strings.HasPrefix(got, TradingStageLogin+","+TradingStageCredentials) {
		t.Errorf("login stages %q", got)
	}
	c := mgr.dex.core
	t.Cleanup(func() { cancelBooked(t, c, o.ID) })
	// Login itself unlocks the wallets an active order needs (VAR, BTC) and
	// the bond asset's with a target tier set (VAR); LTC, which neither
	// needs, is the one only StartTrading unlocks.
	for _, id := range []uint32{mon.BipID, btc.BipID, ltc.BipID} {
		if s := c.WalletState(id); s == nil || !s.Open {
			t.Errorf("DEX %s wallet not unlocked after the start: %+v", dex.BipIDSymbol(id), s)
		}
	}

	w = mgr.WalletWithID(w.GetWalletID()).(*dcr.Asset)
	w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "DEX VAR wallet sync after the start", 2*time.Minute, func() bool {
		s := c.WalletState(mon.BipID)
		return s != nil && s.Synced
	})
	addr, err := c.NewDepositAddress(mon.BipID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := stdaddr.DecodeAddress(addr, utils.DCRSimnetParams)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Internal().DCR.KnownAddress(context.Background(), decoded); err != nil {
		t.Errorf("core's VAR address %s is not the reopened trading wallet's: %v", addr, err)
	}
}

// TestSendSkipsOrderCoins: with an order booked, a send from the trading
// account with the coins left to Skarb spends none of the order's funding
// coins, and Skarb lists none of core's locked coins as spendable.
func TestSendSkipsOrderCoins(t *testing.T) {
	h := newTradingHarness(t)
	appPW := []byte(hStartup)
	host := vardexHosts[utils.Simulation]
	xc, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	ba := xc.BondAssets["var"]
	h.fund(t, float64(ba.Amt)/1e8+0.01, 0)
	assetID := uint32(mon.BipID)
	if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: appPW, Asset: &assetID, Bond: ba.Amt}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		x, err := h.core.Exchange(host)
		if err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		mineVAR(t, 1)
		time.Sleep(2 * time.Second)
		return false
	})
	h.fund(t, 2.5, 0)
	o, err := h.core.Trade(appPW, &core.TradeForm{
		Host: host, IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := o.ID
	t.Cleanup(func() { cancelBooked(t, h.core, id) })
	h.fund(t, 1, 0) // a coin of Skarb's own, enough for the send
	mineVAR(t, 2)   // the funding coins confirmed, so Skarb would list them
	time.Sleep(3 * time.Second)

	funding := map[string]bool{}
	for _, c := range o.FundingCoins {
		funding[c.StringID] = true
	}
	dcrw := h.w.Internal().DCR
	unspents, err := h.w.UnspentOutputs(int32(h.acct))
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range unspents {
		hash, err := chainhash.NewHashFromStr(u.TxID)
		if err != nil {
			t.Fatal(err)
		}
		if dcrw.LockedOutpoint(hash, u.Vout) {
			t.Errorf("Skarb lists locked coin %s:%d as spendable (order funding: %v)", u.TxID, u.Vout, funding[fmt.Sprintf("%s:%d", u.TxID, u.Vout)])
		}
	}

	dest := varCtl(t, "alpha", "getnewaddress")
	if err := h.w.NewUnsignedTx(int32(h.acct), nil); err != nil {
		t.Fatal(err)
	}
	if err := h.w.AddSendDestination(0, dest, 30_000_000, false); err != nil {
		t.Fatal(err)
	}
	if err := dcrw.UnlockAccount(context.Background(), h.acct, []byte(hSpend)); err != nil {
		t.Fatal(err)
	}
	txid, err := h.w.Broadcast(hSpend, "")
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := chainhash.NewHashFromStr(txid)
	txs, _, err := dcrw.GetTransactionsByHashes(context.Background(), []*chainhash.Hash{hash})
	if err != nil || len(txs) != 1 {
		t.Fatalf("the send's tx: %v", err)
	}
	for _, in := range txs[0].TxIn {
		op := fmt.Sprintf("%s:%d", in.PreviousOutPoint.Hash, in.PreviousOutPoint.Index)
		if funding[op] {
			t.Errorf("the send spent the order's funding coin %s", op)
		}
	}
}

// postBond posts a VAR bond with renewal on and waits for the server to hold
// it.
func (h *tradingHarness) postBond(t *testing.T) {
	t.Helper()
	host := vardexHosts[utils.Simulation]
	xc, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	ba := xc.BondAssets["var"]
	h.fund(t, float64(ba.Amt)/1e8+0.01, 0)
	assetID, maintain := uint32(mon.BipID), true
	if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: []byte(hStartup), Asset: &assetID, Bond: ba.Amt, MaintainTier: &maintain}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		x, err := h.core.Exchange(host)
		if err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		mineVAR(t, 1)
		time.Sleep(2 * time.Second)
		return false
	})
}

// settle confirms what was sent to the trading account, so Skarb's sends may
// spend it, and waits for Skarb's wallet to reach the tip.
func (h *tradingHarness) settle(t *testing.T) {
	t.Helper()
	mineVAR(t, 2)
	tip, err := strconv.ParseInt(varCtl(t, "alpha", "getblockcount"), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Skarb at the tip", time.Minute, func() bool { return int64(h.w.GetBestBlockHeight()) >= tip })
}

// send sends atoms of VAR from the trading account to the alpha wallet, with
// utxos picked or, if nil, Skarb's own selection. Its own selection takes
// only coins 2 blocks deep, so send settles first; picked coins are the
// caller's, and settling would mine what spends them.
func (h *tradingHarness) send(t *testing.T, atoms int64, utxos []*sharedW.UnspentOutput) (string, error) {
	t.Helper()
	if utxos == nil {
		h.settle(t)
	}
	if err := h.w.NewUnsignedTx(int32(h.acct), utxos); err != nil {
		t.Fatal(err)
	}
	if err := h.w.AddSendDestination(0, varCtl(t, "alpha", "getnewaddress"), atoms, false); err != nil {
		t.Fatal(err)
	}
	return h.w.Broadcast(hSpend, "")
}

// TestTradingAccountSends: the guards on Skarb's own sends from the trading
// account, with VAR the bond asset and renewal on. A send larger than core's
// available VAR is refused, naming it, and one within it succeeds with the
// account locked and leaves it locked. A send whose picked coin was locked
// after the coin list was shown is refused, and so is one whose picked coins
// an order's split spent. With core stopped (a start that
// went on without trading) any send from the account is refused.
func TestTradingAccountSends(t *testing.T) {
	h := newTradingHarness(t)
	ctx := context.Background()
	dcrw := h.w.Internal().DCR
	h.postBond(t)
	h.fund(t, 2.5, 0)
	var bal *core.WalletBalance
	waitFor(t, "core's bond reserve", 2*time.Minute, func() bool {
		bal, _ = h.core.AssetBalance(mon.BipID)
		return bal != nil && bal.BondReserves > 0
	})

	h.settle(t)
	var over *TradingSendOverError
	if _, err := h.send(t, int64(bal.Available)+1e7, nil); !errors.As(err, &over) || over.Available <= 0 || over.Available > int64(bal.Available) {
		t.Errorf("send over core's available %d: %v", bal.Available, err)
	}

	// Max: the recipient is the sweep's change output, and all of it counts.
	if err := h.w.NewUnsignedTx(int32(h.acct), nil); err != nil {
		t.Fatal(err)
	}
	if err := h.w.AddSendDestination(0, varCtl(t, "alpha", "getnewaddress"), 0, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.w.Broadcast(hSpend, ""); !errors.As(err, &over) {
		t.Errorf("Max send from the trading account: %v, want at most %d available", err, bal.Available)
	}

	if err := dcrw.LockAccount(ctx, h.acct); err != nil {
		t.Fatal(err)
	}
	if _, err := h.send(t, 30_000_000, nil); err != nil {
		t.Fatalf("send within core's available VAR: %v", err)
	}
	waitFor(t, "Skarb's lock after the send", 10*time.Second, func() bool {
		unlocked, _ := dcrw.AccountUnlocked(ctx, h.acct)
		return !unlocked
	})

	// The coin list as shown, then a coin from it locked, by the call core's
	// FundOrder makes through the host wallet (LockUnspent, an outpoint
	// lock): core funds through a split with a bond reserve to keep, which
	// spends coins instead of locking them.
	h.settle(t)
	shown, err := h.w.UnspentOutputs(int32(h.acct))
	if err != nil || len(shown) == 0 {
		t.Fatalf("coin list: %v", err)
	}
	picked, err := chainhash.NewHashFromStr(shown[0].TxID)
	if err != nil {
		t.Fatal(err)
	}
	// Just under core's available VAR before the lock: after it, the guard
	// alone would refuse the send for the amount, not as a coin in use.
	before, err := h.core.AssetBalance(mon.BipID)
	if err != nil || before.Available < 2e6 {
		t.Fatalf("core's available VAR: %v, %v", before, err)
	}
	dcrw.LockOutpoint(picked, shown[0].Vout)
	if _, err := h.send(t, int64(before.Available)-1e6, shown); err == nil || err.Error() != utils.ErrCoinInUse {
		t.Errorf("send of a picked coin locked after the list was shown: %v, want %s", err, utils.ErrCoinInUse)
	}
	dcrw.UnlockOutpoint(picked, shown[0].Vout)

	// Every coin locked: core reports the reserve capped at 0 available, the
	// rest as a deficit. The send is refused for the amount, not for a
	// reserve not set yet.
	var locked []*chainhash.Hash
	for _, u := range shown {
		hash, err := chainhash.NewHashFromStr(u.TxID)
		if err != nil {
			t.Fatal(err)
		}
		dcrw.LockOutpoint(hash, u.Vout)
		locked = append(locked, hash)
	}
	if err := (tradingGuard{mgr: h.mgr, w: h.w}).CheckSend(h.acct, cointype.CoinTypeVAR, 1); !errors.As(err, &over) || over.Available != 0 {
		t.Errorf("send with every coin locked: %v, want at most 0 available", err)
	}
	for i, u := range shown {
		dcrw.UnlockOutpoint(locked[i], u.Vout)
	}

	// And picked coins an order's split spent after the list was shown: the
	// wallet refuses the send at publish, and Skarb gives the same refusal.
	h.settle(t)
	shown, err = h.w.UnspentOutputs(int32(h.acct))
	if err != nil || len(shown) == 0 {
		t.Fatalf("coin list: %v", err)
	}
	o, err := h.core.Trade([]byte(hStartup), &core.TradeForm{
		Host: vardexHosts[utils.Simulation], IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
		Options: map[string]string{"swapsplit": "true"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := o.ID
	cancelled := false // the test stops core before its cleanups run
	t.Cleanup(func() {
		if !cancelled {
			cancelBooked(t, h.core, id)
		}
	})
	// Spent, not locked: else the lock check refuses and the publish's
	// double spend is not what is tested.
	for _, u := range shown {
		hash, _ := chainhash.NewHashFromStr(u.TxID)
		if dcrw.LockedOutpoint(hash, u.Vout) {
			t.Fatalf("picked coin %s:%d locked, not spent by the order's split", u.TxID, u.Vout)
		}
	}
	if _, err := h.send(t, 10_000_000, shown); err == nil || err.Error() != utils.ErrCoinInUse {
		t.Errorf("send of picked coins an order's split spent: %v, want %s", err, utils.ErrCoinInUse)
	}

	h.fund(t, 1, 0) // a coin of Skarb's own: the order took the others
	h.settle(t)
	cancelBooked(t, h.core, id)
	cancelled = true
	h.mgr.stopCore(false)
	if _, err := h.send(t, 10_000_000, nil); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("send with core stopped: %v, want %v", err, ErrTradingNotRunning)
	}

}

// TestTradingAccountSKA: 1000 SKA1 in the trading account, which read as VAR
// would be 1000 VAR, far over what the test funds. Core's VAR balance leaves
// it out and its history lists no SKA1 transaction; an order over the
// account's VAR is refused for funds, and a smaller one is funded from VAR
// outputs; Skarb's own VAR and SKA1 sends from the account each stay in their
// coin.
func TestTradingAccountSKA(t *testing.T) {
	h := newTradingHarness(t)
	dcrw := h.w.Internal().DCR
	h.postBond(t)
	h.fund(t, 2.5, 0)

	addr, err := h.w.CurrentAddress(int32(h.acct))
	if err != nil {
		t.Fatal(err)
	}
	skaTx := strings.TrimSpace(varCtl(t, "alpha", "sendmany", "default", fmt.Sprintf(`{"%s":"1000"}`, addr), "1", "", "1"))
	mineVAR(t, 2)
	waitFor(t, "Skarb to see the SKA1", time.Minute, func() bool {
		us, _ := h.w.UnspentOutputs(int32(h.acct))
		for _, u := range us {
			if u.TxID == skaTx {
				return true
			}
		}
		return false
	})

	const tooMuch = 100e8 // atoms: the test funds about 3 VAR
	bal, err := h.core.AssetBalance(mon.BipID)
	if err != nil {
		t.Fatal(err)
	}
	if total := bal.Available + bal.Locked + bal.Immature; total >= tooMuch {
		t.Errorf("core's VAR balance %d counts the SKA1", total)
	}
	// noSKAInHistory pays the account VAR after the SKA1 transactions and
	// waits for core's VAR history to list it, so core's scan has passed
	// them, then checks it lists none of them.
	noSKAInHistory := func(skaTxids ...string) {
		t.Helper()
		control, _, _ := strings.Cut(h.fund(t, 0.1, 0), ":")
		var listed []string
		waitFor(t, "core's VAR history to list a later VAR payment", 2*time.Minute, func() bool {
			hist, err := h.core.TxHistory(mon.BipID, 0, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			listed = listed[:0]
			seen := false
			for _, tx := range hist {
				seen = seen || tx.ID == control
				if slices.Contains(skaTxids, tx.ID) || tx.Amount >= tooMuch {
					listed = append(listed, fmt.Sprintf("%+v", tx))
				}
			}
			if !seen {
				mineVAR(t, 1)
				time.Sleep(2 * time.Second)
			}
			return seen
		})
		for _, tx := range listed {
			t.Errorf("core's VAR history lists an SKA1 transaction: %s", tx)
		}
	}
	noSKAInHistory(skaTx)

	// coinTypes are the coin types of a transaction's inputs and outputs.
	coinTypes := func(txid string) map[cointype.CoinType]bool {
		t.Helper()
		hash, _ := chainhash.NewHashFromStr(txid)
		txs, _, err := dcrw.GetTransactionsByHashes(context.Background(), []*chainhash.Hash{hash})
		if err != nil || len(txs) != 1 {
			t.Fatalf("tx %s: %v", txid, err)
		}
		cts := map[cointype.CoinType]bool{}
		for _, out := range txs[0].TxOut {
			cts[out.CoinType] = true
		}
		for _, in := range txs[0].TxIn {
			prev, _, err := dcrw.GetTransactionsByHashes(context.Background(), []*chainhash.Hash{&in.PreviousOutPoint.Hash})
			if err != nil || len(prev) != 1 {
				t.Fatalf("input %v: %v", in.PreviousOutPoint, err)
			}
			cts[prev[0].TxOut[in.PreviousOutPoint.Index].CoinType] = true
		}
		return cts
	}

	// 10 VAR: over the account's VAR (about 3), far under the SKA1 read as VAR.
	big := &core.TradeForm{
		Host: vardexHosts[utils.Simulation], IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 10e8, Rate: 1_000_000,
	}
	if o, err := h.core.Trade([]byte(hStartup), big); err == nil {
		t.Cleanup(func() { cancelBooked(t, h.core, o.ID) })
		t.Error("10 VAR order funded with about 3 VAR in the account")
	} else if !strings.Contains(err.Error(), "not enough to cover") {
		t.Errorf("10 VAR order: %v, want refused for funds", err)
	}
	o, err := h.core.Trade([]byte(hStartup), &core.TradeForm{
		Host: vardexHosts[utils.Simulation], IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := o.ID
	t.Cleanup(func() { cancelBooked(t, h.core, id) })
	for _, c := range o.FundingCoins {
		txid, vout, _ := strings.Cut(c.StringID, ":")
		hash, _ := chainhash.NewHashFromStr(txid)
		n, _ := strconv.Atoi(vout)
		txs, _, err := dcrw.GetTransactionsByHashes(context.Background(), []*chainhash.Hash{hash})
		if err != nil || len(txs) != 1 || n >= len(txs[0].TxOut) {
			t.Fatalf("order funding coin %s: %v", c.StringID, err)
		}
		if ct := txs[0].TxOut[n].CoinType; ct != cointype.CoinTypeVAR {
			t.Errorf("order funding coin %s: coin type %v", c.StringID, ct)
		}
	}

	h.settle(t)
	varTx, err := h.send(t, 30_000_000, nil)
	if err != nil {
		t.Fatalf("VAR send: %v", err)
	}
	if cts := coinTypes(varTx); len(cts) != 1 || !cts[cointype.CoinTypeVAR] {
		t.Errorf("VAR send: coin types %v", cts)
	}

	if err := h.w.NewUnsignedTx(int32(h.acct), nil); err != nil {
		t.Fatal(err)
	}
	if err := h.w.SetTxCoinType(cointype.CoinType(1)); err != nil {
		t.Fatal(err)
	}
	if err := h.w.AddSendDestinationBig(0, varCtl(t, "alpha", "getnewaddress"), 5e18, "5000000000000000000", false, false); err != nil {
		t.Fatal(err)
	}
	skaSend, err := h.w.Broadcast(hSpend, "")
	if err != nil {
		t.Fatalf("SKA1 send: %v", err)
	}
	if cts := coinTypes(skaSend); len(cts) != 1 || !cts[cointype.CoinType(1)] {
		t.Errorf("SKA1 send: coin types %v", cts)
	}
	noSKAInHistory(skaTx, skaSend)
}

// dexServer stops or starts the dcrdex harness's server, in its tmux window;
// a start runs it on the same database, so accounts and bonds stay.
func dexServer(t *testing.T, start bool) {
	t.Helper()
	if !start {
		t.Cleanup(func() {
			if !dexServerUp() { // a run typed into a running server's window would go to it
				dexServer(t, true)
			}
		})
	}
	home, _ := os.UserHomeDir()
	keys := []string{"C-c"}
	if start {
		keys = []string{filepath.Join(home, "dextest", "dcrdex", "run"), "C-m"}
	}
	args := append([]string{"send-keys", "-t", "dcrdex-harness:0"}, keys...)
	if out, err := exec.Command(filepath.Join(home, "dextest", "bin-tmux", "tmux"), args...).CombinedOutput(); err != nil {
		t.Fatalf("tmux %v: %v %s", args, err, out)
	}
	waitFor(t, fmt.Sprintf("the VARDEX server up=%v", start), time.Minute, func() bool {
		return dexServerUp() == start
	})
}

func dexServerUp() bool {
	conn, err := net.DialTimeout("tcp", vardexHosts[utils.Simulation], time.Second)
	if err == nil {
		conn.Close()
	}
	return err == nil
}

// restart shuts h's Skarb down and starts it again on the same data: wallets
// opened, trading started, the wallet synced over SPV.
func (h *tradingHarness) restart(t *testing.T) *tradingHarness {
	t.Helper()
	shutdown(h.mgr)
	dir := filepath.Dir(h.mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}
	w := mgr.WalletWithID(h.w.GetWalletID()).(*dcr.Asset)
	w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the restarted wallet synced", 2*time.Minute, func() bool { return w.IsSynced() })
	c := mgr.dex.core
	waitFor(t, "core's VAR wallet with peers", time.Minute, func() bool {
		st := c.WalletState(mon.BipID)
		return st != nil && st.PeerCount > 0
	})
	return &tradingHarness{mgr: mgr, w: w, acct: h.acct, core: c}
}

// TestSendBeforeServer: with VAR the bond asset and renewal on, and the
// VARDEX server stopped since Skarb started, core holds no server config and
// no bond reserve, and a send from the trading account is refused. The
// refusal lifts once the server is back and core reports the reserve, and,
// with the server out again since a restart, once the VARDEX account is
// disabled, an order booked before the server went notwithstanding.
func TestSendBeforeServer(t *testing.T) {
	h := newTradingHarness(t)
	h.postBond(t)
	h.fund(t, 2.5, 0)
	h.settle(t)
	host := vardexHosts[utils.Simulation]

	stopServer := func() { dexServer(t, false) }
	refused := func(h *tradingHarness, when string) {
		t.Helper()
		x, err := h.core.Exchange(host)
		if err != nil || len(x.Assets) != 0 {
			t.Fatalf("%s: core holds a server config (%v)", when, err)
		}
		if _, err := h.send(t, 10_000_000, nil); !errors.Is(err, ErrTradingNoServer) {
			t.Errorf("%s: send %v, want %v", when, err, ErrTradingNoServer)
		}
	}

	// The server comes back.
	stopServer()
	h2 := h.restart(t)
	refused(h2, "server out since the start")
	dexServer(t, true)
	waitFor(t, "core's bond reserve", 3*time.Minute, func() bool {
		bal, err := h2.core.AssetBalance(mon.BipID)
		return err == nil && bal.BondReserves > 0
	})
	h2.settle(t)
	if _, err := h2.send(t, 10_000_000, nil); err != nil {
		t.Errorf("send once the server is back: %v", err)
	}
	h2.settle(t) // the change confirmed, to send from after the restart

	// The account is disabled, the server still out, with an order booked
	// before it went: core revokes it at the login with no server config,
	// so the account has no active order to keep it from being disabled.
	o, err := h2.core.Trade([]byte(hStartup), &core.TradeForm{
		Host: host, IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the order booked", time.Minute, func() bool {
		ord, err := h2.core.Order(o.ID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	h2.settle(t) // the order's split confirmed, to send from after the restart
	stopServer()
	h3 := h2.restart(t)
	refused(h3, "server out since the second start")
	if ord, err := h3.core.Order(o.ID); err != nil || ord.Status != order.OrderStatusRevoked {
		t.Fatalf("order booked before the server went: %v, want revoked", err)
	}
	if err := h3.core.ToggleAccountStatus([]byte(hStartup), host, true); err != nil {
		t.Fatal(err)
	}
	if x, err := h3.core.Exchange(host); err != nil || !x.Disabled || len(x.Assets) != 0 {
		t.Fatalf("disabled account with no config: %+v, %v", x, err)
	}
	if _, err := h3.send(t, 10_000_000, nil); err != nil {
		t.Errorf("send once the account is disabled: %v", err)
	}
}

func btcCtl(t *testing.T, script string, args ...string) string {
	t.Helper()
	return nativeCtl(t, "btc", script, args...)
}

// nativeCtl runs one of the BTC or LTC harness's ctl scripts; chain is "btc"
// or "ltc".
func nativeCtl(t *testing.T, chain, script string, args ...string) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	cmd := exec.Command(filepath.Join(home, "dextest", chain, "harness-ctl", script), args...)
	cmd.Dir = filepath.Dir(cmd.Path)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(home, "dextest", "bin-"+chain)+":"+os.Getenv("PATH")) // the harness's bitcoin-cli or litecoin-cli
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s %v: %v: %s", chain, script, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newCounterparty starts a second DEX client to trade against Skarb's core:
// the VAR harness's trading1 wallet and the BTC harness's beta wallet, a BTC
// bond. stop shuts it down, as a client that quits mid-swap. Each run leaves
// its bond and a stopped trade's BTC funding coin locked in beta, until beta's
// bitcoind restarts.
func newCounterparty(t *testing.T) (c *core.Core, stop func()) {
	t.Helper()
	home, _ := os.UserHomeDir()
	dir := t.TempDir()
	c, err := core.New(&core.Config{
		DBPath: filepath.Join(dir, "dexc.db"), Net: dex.Simnet, NoRateSources: true,
		NoAutoWalletLock: true, // trading1 and beta are shared: leave them unlocked
		Logger:           dex.NewLogger("CPTY", slog.LevelInfo, os.Stdout),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	<-c.Ready()

	pw := []byte("counterparty pass")
	if _, err := c.InitializeClient(pw, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Login(pw); err != nil {
		t.Fatal(err)
	}
	varCfg, err := config.Parse(filepath.Join(home, "dextest", "var", "trading1", "trading1.conf"))
	if err != nil {
		t.Fatal(err)
	}
	varCfg["account"] = "default"
	btcCfg, err := config.Parse(filepath.Join(home, "dextest", "btc", "beta", "beta.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*core.WalletForm{
		{AssetID: mon.BipID, Type: "dcrwalletRPC", Config: varCfg},
		{AssetID: btc.BipID, Type: "bitcoindRPC", Config: btcCfg},
	} {
		if err := c.CreateWallet(pw, []byte("abc"), f); err != nil {
			t.Fatalf("counterparty wallet %d: %v", f.AssetID, err)
		}
	}
	host := vardexHosts[utils.Simulation]
	xc, err := c.GetDEXConfig(host, nil)
	if err != nil {
		t.Fatal(err)
	}
	assetID, maintain := uint32(btc.BipID), false
	if _, err := c.PostBond(&core.PostBondForm{Addr: host, AppPass: pw, Asset: &assetID, Bond: xc.BondAssets["btc"].Amt, MaintainTier: &maintain}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to hold the counterparty's bond", 3*time.Minute, func() bool {
		x, err := c.Exchange(host)
		if err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		btcCtl(t, "mine-alpha", "1")
		time.Sleep(2 * time.Second)
		return false
	})
	return c, stop
}

// swapRig trades VAR/BTC between Skarb (h) and a second DEX client (cp) on
// the harnesses, one lot at a time, Skarb always the maker.
type swapRig struct {
	t      *testing.T
	h      *tradingHarness
	cp     *core.Core
	stopCp func()
}

// newSwapRig gives Skarb a bond, two VAR coins and BTC, and starts the
// counterparty. Needs the client built with the dcrdex harness's lock times.
func newSwapRig(t *testing.T) *swapRig {
	return swapRigOn(t, newTradingHarness(t))
}

// swapRigOn is newSwapRig on h.
func swapRigOn(t *testing.T, h *tradingHarness) *swapRig {
	t.Helper()
	if dex.LockTimeMaker(dex.Simnet) != 2*time.Minute || dex.LockTimeTaker(dex.Simnet) != time.Minute {
		t.Fatal("build with the dcrdex harness's lock times: go test -tags harness -ldflags \"-X 'decred.org/dcrdex/dex.testLockTimeTaker=1m' -X 'decred.org/dcrdex/dex.testLockTimeMaker=2m'\"")
	}
	h.postBond(t)
	h.fund(t, 3, 0)
	h.fund(t, 3, 0) // two coins: orders lock or split one, sends take the other
	btcAddr, err := h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	btcCtl(t, "alpha", "sendtoaddress", btcAddr, "0.1")
	btcCtl(t, "mine-alpha", "1")
	h.settle(t)
	cp, stopCp := newCounterparty(t)
	return &swapRig{t: t, h: h, cp: cp, stopCp: stopCp}
}

func (r *swapRig) order(c *core.Core, pw string, sell bool) dex.Bytes {
	r.t.Helper()
	o, err := c.Trade([]byte(pw), &core.TradeForm{
		Host: vardexHosts[utils.Simulation], IsLimit: true, Sell: sell, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: 1_000_000,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return o.ID
}

// match is Skarb's match of order id, nil until there is one.
func (r *swapRig) match(id dex.Bytes) *core.Match {
	ord, err := r.h.core.Order(id)
	if err != nil || len(ord.Matches) == 0 {
		return nil
	}
	return ord.Matches[0]
}

// mined waits for done, mining a block on each chain every 3 s.
func (r *swapRig) mined(what string, timeout time.Duration, done func() bool) {
	r.t.Helper()
	waitFor(r.t, what, timeout, func() bool {
		if done() {
			return true
		}
		mineVAR(r.t, 1)
		btcCtl(r.t, "mine-alpha", "1")
		time.Sleep(3 * time.Second)
		return false
	})
}

// trade books Skarb's order first, so Skarb is the maker and swaps first,
// then runs between, if set, then places the counterparty's order, which
// makes the match.
func (r *swapRig) trade(skarbSells bool, between func()) dex.Bytes {
	r.t.Helper()
	c := r.h.core
	id := r.order(c, hStartup, skarbSells)
	// A run failing before the match leaves no order for the next test's
	// counterparty to match against first.
	r.t.Cleanup(func() {
		if r.t.Failed() {
			cancelBooked(r.t, c, id)
		}
	})
	waitFor(r.t, "Skarb's order booked", time.Minute, func() bool {
		ord, err := r.h.core.Order(id)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	if between != nil {
		between()
	}
	r.order(r.cp, "counterparty pass", !skarbSells)
	return id
}

func (r *swapRig) maker(what string, id dex.Bytes) {
	r.t.Helper()
	if m := r.match(id); m.Side != order.Maker {
		r.t.Errorf("%s: Skarb is the %v, want the maker", what, m.Side)
	}
}

// redeemed waits for a trade's redeem and checks Skarb was the maker.
func (r *swapRig) redeemed(what string, id dex.Bytes) {
	r.t.Helper()
	r.mined(what+" redeemed", 5*time.Minute, func() bool {
		m := r.match(id)
		return m != nil && m.Status >= order.MakerRedeemed
	})
	r.maker(what, id)
}

// refund: Skarb sells VAR to a counterparty that quits once matched, before
// it can swap; after Skarb's swap and afterSwap, Skarb refunds the swap after
// its lock time. The counterparty is gone after it.
func (r *swapRig) refund(between, afterSwap func()) {
	r.t.Helper()
	id := r.trade(true, between)
	waitFor(r.t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	r.stopCp()
	r.maker("refund", id)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	if afterSwap != nil {
		afterSwap()
	}
	r.mined("the refund", 6*time.Minute, func() bool { return r.match(id).Refund != nil })
}

// relock is Skarb's lock of the trading account, which core holds unlocked
// after placing an order.
func (h *tradingHarness) relock(t *testing.T) {
	t.Helper()
	dcrw := h.w.Internal().DCR
	if unlocked, _ := dcrw.AccountUnlocked(context.Background(), h.acct); unlocked {
		if err := dcrw.LockAccount(context.Background(), h.acct); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the trading account locked", 10*time.Second, func() bool {
		unlocked, _ := dcrw.AccountUnlocked(context.Background(), h.acct)
		return !unlocked
	})
}

// TestSwapsAfterSend: after a send from the trading account and Skarb's lock
// following it, a swap from the account, a redeem into it and a refund to it
// each succeed: core unlocks the account again for each. Each runs after a
// send and Skarb's lock since the order was placed (placing it unlocks).
func TestSwapsAfterSend(t *testing.T) {
	r := newSwapRig(t)
	h := r.h
	dcrw := h.w.Internal().DCR
	// A send from the trading account and Skarb's lock after it.
	sendAndRelock := func() {
		t.Helper()
		if _, err := h.send(t, 10_000_000, nil); err != nil {
			t.Fatalf("send: %v", err)
		}
		waitFor(t, "Skarb's lock after the send", 10*time.Second, func() bool {
			unlocked, _ := dcrw.AccountUnlocked(context.Background(), h.acct)
			return !unlocked
		})
	}
	// Skarb sells VAR: its swap goes out from the trading account.
	r.redeemed("the sale", r.trade(true, sendAndRelock))
	// Skarb buys VAR: its redeem pays into the trading account.
	r.redeemed("the purchase", r.trade(false, sendAndRelock))
	r.refund(sendAndRelock, sendAndRelock)
}

// TestSwapsAfterPassphraseChange: a change of the trading wallet's spending
// passphrase also changes the trading account's own and the password the DEX
// client stores. A match in flight across the change redeems into the
// account after Skarb's lock; given a wrong startup passphrase the change
// leaves the wallet as it was; and after the change and Skarb's lock, a login
// with Skarb's unlock after it, and a swap, redeem and refund each succeed.
func TestSwapsAfterPassphraseChange(t *testing.T) {
	const spend2, spend3 = "second spending pass", "third spending pass"
	r := newSwapRig(t)
	h := r.h
	ctx := context.Background()
	id := h.w.GetWalletID()

	// In flight: Skarb buys VAR; after its BTC swap the passphrase changes
	// and Skarb locks the account, and the redeem into it needs core to
	// unlock it with the new one.
	bought := r.trade(false, nil)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { m := r.match(bought); return m != nil && m.Swap != nil })
	if err := h.mgr.ChangeSpendingPassphrase(id, hSpend, spend2, hStartup, sharedW.PassphraseTypePass); err != nil {
		t.Fatalf("change: %v", err)
	}
	h.relock(t)
	r.redeemed("the purchase in flight", bought)

	// A wrong startup passphrase: refused once the wallet and the account
	// have changed, and both changed back.
	if err := h.mgr.ChangeSpendingPassphrase(id, spend2, spend3, "wrong startup pass", sharedW.PassphraseTypePin); err == nil {
		t.Fatal("change with a wrong startup passphrase accepted")
	}
	dcrw := h.w.Internal().DCR
	if _, err := h.w.DecryptSeed(spend2); err != nil {
		t.Errorf("stored mnemonic under the old passphrase: %v", err)
	}
	if _, err := h.w.DecryptSeed(spend3); err == nil {
		t.Error("stored mnemonic opens with the refused passphrase")
	}
	if err := dcrw.Unlock(ctx, []byte(spend2), nil); err != nil {
		t.Errorf("wallet under the old passphrase: %v", err)
	}
	dcrw.Lock()
	if got := h.w.GetPrivatePassphraseType(); got != sharedW.PassphraseTypePass {
		t.Errorf("passphrase type %d", got)
	}
	h.relock(t)
	if err := dcrw.UnlockAccount(ctx, h.acct, []byte(spend2)); err != nil {
		t.Errorf("trading account under the old passphrase: %v", err)
	}
	h.relock(t)
	if err := h.core.OpenWallet(mon.BipID, []byte(hStartup)); err != nil {
		t.Errorf("core unlocking the account with its stored password: %v", err)
	}
	h.relock(t)

	// A login and Skarb's unlock after it, then a swap, a redeem and a
	// refund, each with Skarb's lock between the order and the match.
	r.h = h.restart(t)
	h = r.h
	relock := func() { h.relock(t) }
	r.redeemed("the sale", r.trade(true, relock))
	r.redeemed("the purchase", r.trade(false, relock))
	r.refund(relock, relock)
}

// TestSendAllThenRenewal: with VAR the bond asset and renewal on, a send of
// all of core's available VAR from the trading account, the fee taken from
// the amount, succeeds, and the next renewal posts its bond from what core
// kept back.
func TestSendAllThenRenewal(t *testing.T) {
	h := newTradingHarness(t)
	h.postBond(t)
	h.fund(t, 2, 0)
	h.settle(t)
	var bal *core.WalletBalance
	waitFor(t, "core's bond reserve", 2*time.Minute, func() bool {
		var err error
		bal, err = h.core.AssetBalance(mon.BipID)
		return err == nil && bal.BondReserves > 0
	})
	feed := h.core.NotificationFeed()
	defer feed.ReturnFeed()

	if err := h.w.NewUnsignedTx(int32(h.acct), nil); err != nil {
		t.Fatal(err)
	}
	if err := h.w.AddSendDestinationBig(0, varCtl(t, "alpha", "getnewaddress"), int64(bal.Available), "", false, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.w.Broadcast(hSpend, ""); err != nil {
		t.Fatalf("send of all %d available, fee from the amount: %v", bal.Available, err)
	}
	if after, err := h.core.AssetBalance(mon.BipID); err != nil || after.Available > 1e5 {
		t.Fatalf("core's available VAR after the send: %+v, %v", after, err)
	}

	// Simnet bonds expire in minutes; renewal posts when the bond weakens.
	deadline := time.After(10 * time.Minute)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case n := <-feed.C:
			switch n.Topic() {
			case core.TopicBondConfirming:
				return // the renewal's bond is posted
			case core.TopicBondPostError:
				t.Fatalf("renewal: %s", n.Details())
			case core.TopicBondRefunded: // a renewal funded by the refund, not the reserve
				t.Fatalf("old bond refunded before the renewal: %s", n.Details())
			}
		case <-tick.C:
			mineVAR(t, 1)
		case <-deadline:
			t.Fatal("no renewal bond within 10 minutes")
		}
	}
}

// blocked runs the reset's check and returns its refusal, failing the test on
// any other outcome.
func (h *tradingHarness) blocked(t *testing.T, what string) *TradingResetBlockedError {
	t.Helper()
	_, err := h.mgr.CheckTradingReset(hStartup)
	var b *TradingResetBlockedError
	if !errors.As(err, &b) {
		t.Fatalf("%s: check %v, want a refusal", what, err)
	}
	return b
}

// nativeCredit is the wait for core's BTC or LTC wallet to show a transaction
// just mined. A new wallet can report itself synced once and then go through
// the whole simnet chain again, a block and a database commit at a time, with
// the transaction shown at the end: 84 s for 972 BTC blocks on 2026-12-16, and
// the chain grows with each run.
const nativeCredit = 5 * time.Minute

// coreBTC waits for core's BTC balance, available, immature and locked
// together, to reach atoms.
func (h *tradingHarness) coreBTC(t *testing.T, what string, ok func(uint64) bool) {
	t.Helper()
	waitFor(t, what, nativeCredit, func() bool {
		bal, err := h.core.AssetBalance(btc.BipID)
		return err == nil && ok(bal.Available+bal.Immature+bal.Locked)
	})
}

// ltcSynced waits for core's LTC wallet, if the server lists LTC, to sync:
// until then a reset gives the wait line.
func (h *tradingHarness) ltcSynced(t *testing.T) {
	t.Helper()
	waitFor(t, "core's LTC wallet synced", 2*time.Minute, func() bool {
		s := h.core.WalletState(ltc.BipID)
		return s == nil || s.Synced
	})
}

// TestResetBlockers: the reset of the trading data, and so the trading
// wallet's delete, is refused while core holds a BTC balance it can send, an
// order or a match, or a VAR bond, posted and not yet stored by the server or
// held by it; with the server out of reach, the refusal adds disabling the
// account. A BTC balance too small to send is only named for the confirm.
func TestResetBlockers(t *testing.T) {
	r := &swapRig{t: t, h: newTradingHarness(t)}
	h := r.h
	host := vardexHosts[utils.Simulation]
	// An unsynced native wallet gives the wait line; LTC is not waited for
	// by the harness's setup.
	if _, err := h.mgr.CheckTradingReset(hStartup); err != nil && !errors.Is(err, ErrTradingTurningOn) {
		t.Fatalf("check before the native wallets synced: %v", err)
	}
	h.ltcSynced(t)
	if dust, err := h.mgr.CheckTradingReset(hStartup); err != nil || dust != nil {
		t.Fatalf("check with nothing held: %v, %v", dust, err)
	}

	// BTC: a remainder too small to send, then a balance core can send.
	btcAddr, err := h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	btcCtl(t, "alpha", "sendtoaddress", btcAddr, "0.000003")
	btcCtl(t, "mine-alpha", "1")
	h.coreBTC(t, "the dust in core's BTC wallet", func(a uint64) bool { return a == 300 })
	dust, err := h.mgr.CheckTradingReset(hStartup)
	if err != nil || len(dust) != 1 || dust[0].Symbol != "BTC" || dust[0].Atoms != 300 {
		t.Fatalf("check with 300 sats: %v, %v; want them as dust", dust, err)
	}
	btcCtl(t, "alpha", "sendtoaddress", btcAddr, "0.1")
	btcCtl(t, "mine-alpha", "1")
	h.coreBTC(t, "0.1 BTC in core's BTC wallet", func(a uint64) bool { return a > 300 })
	const btcHeld uint64 = 1e7 + 300 // 0.1 BTC and the 300 sats
	if b := h.blocked(t, "BTC balance"); len(b.Balances) != 1 || b.Balances[0].Symbol != "BTC" || b.Balances[0].Atoms != btcHeld || b.Match || b.Booked || len(b.Bonds) > 0 {
		t.Errorf("BTC balance: %+v, want the BTC balance of %d alone", b, btcHeld)
	}
	if err := h.mgr.ResetTrading(hStartup); err == nil {
		t.Fatal("reset with a BTC balance passed")
	}
	var blocked *TradingResetBlockedError
	if err := h.mgr.DeleteWallet(h.w.GetWalletID(), hSpend, hStartup); !errors.As(err, &blocked) || h.mgr.WalletWithID(h.w.GetWalletID()) == nil || h.mgr.TradingWalletID() != h.w.GetWalletID() {
		t.Fatalf("delete of the trading wallet with a BTC balance: %v, want it refused and the wallet kept", err)
	}
	// Sent out, so each refusal below has its blocker alone.
	if _, err := h.core.Send([]byte(hStartup), btc.BipID, btcHeld, strings.TrimSpace(btcCtl(t, "alpha", "getnewaddress")), true); err != nil {
		t.Fatal(err)
	}
	btcCtl(t, "mine-alpha", "1")
	h.coreBTC(t, "core's BTC wallet empty", func(a uint64) bool { return a == 0 })

	// A VAR bond, broadcast and not yet held by the server, then held.
	xc, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	ba := xc.BondAssets["var"]
	h.fund(t, float64(ba.Amt)/1e8+0.01, 0)
	assetID, maintain := uint32(mon.BipID), true
	if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: []byte(hStartup), Asset: &assetID, Bond: ba.Amt, MaintainTier: &maintain}); err != nil {
		t.Fatal(err)
	}
	bondNamed := func(what string) {
		t.Helper()
		b := h.blocked(t, what)
		if len(b.Bonds) != 1 || b.Bonds[0].Symbol != "VAR" || b.Bonds[0].Atoms != ba.Amt || !b.Bonds[0].RefundAfter.After(time.Now()) || len(b.Balances) > 0 {
			t.Errorf("%s: bonds %+v, want the VAR bond of %d with a refund date ahead", what, b.Bonds, ba.Amt)
		}
		if b.ServerUnreached {
			t.Errorf("%s: server named unreached", what)
		}
	}
	bondNamed("bond broadcast")
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		x, err := h.core.Exchange(host)
		if err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		mineVAR(t, 1)
		time.Sleep(2 * time.Second)
		return false
	})
	bondNamed("bond held")

	// An order booked, then its match.
	h.fund(t, 3, 0)
	h.fund(t, 3, 0)
	h.settle(t)
	r.cp, r.stopCp = newCounterparty(t)
	id := r.trade(true, func() {
		if b := h.blocked(t, "order booked"); !b.Booked || b.Match {
			t.Errorf("order booked: booked %v, match %v", b.Booked, b.Match)
		}
	})
	waitFor(t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	if b := h.blocked(t, "match"); !b.Match || b.Booked {
		t.Errorf("match: match %v, booked %v", b.Match, b.Booked)
	}
	if err := h.mgr.ResetTrading(hStartup); err == nil {
		t.Fatal("reset with a match passed")
	}
	r.redeemed("the sale", id)
	r.mined("the trade done", 3*time.Minute, func() bool { return !h.core.Active() })
	if b := h.blocked(t, "after the trade"); b.Match || b.Booked {
		t.Error("after the trade: an order still named")
	}

	// The server out of reach: disabling the account is named too.
	dexServer(t, false)
	waitFor(t, "core to lose the server", time.Minute, func() bool {
		x, err := h.core.Exchange(host)
		return err == nil && x.ConnectionStatus != comms.Connected
	})
	// Core keeps the config it read, and refunds by it.
	if b := h.blocked(t, "server lost"); b.ServerUnreached || len(b.Bonds) != 1 {
		t.Errorf("server lost after it was reached: %+v, want the bond and no server line", b)
	}
	h = h.restart(t)
	if b := h.blocked(t, "server out of reach"); !b.ServerUnreached || len(b.Bonds) != 1 {
		t.Errorf("server out of reach since the start: %+v, want the bond and the server named", b)
	}
	dexServer(t, true)
	if _, err := os.Stat(h.mgr.dexDir()); err != nil {
		t.Errorf("DEX data after the refusals: %v", err)
	}
}

// TestResetThenSwitch: with nothing held, the reset deletes the trading data
// and turns trading off; turning trading on with another wallet then
// initializes core from that wallet's seed, and the first wallet keeps its
// trading account.
func TestResetThenSwitch(t *testing.T) {
	h := newTradingHarness(t)
	h.ltcSynced(t)
	w2 := newSyncedWallet(t, h.mgr, "w2")
	if err := h.mgr.TurnOnTrading(w2.GetWalletID(), hSpend, hStartup, nil); !errors.Is(err, ErrTradingSetUp) {
		t.Fatalf("turn-on with another wallet before the reset: %v, want %v", err, ErrTradingSetUp)
	}
	if err := h.mgr.ResetTrading(hStartup); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if h.mgr.TradingWalletID() != -1 || h.mgr.dex.core != nil {
		t.Fatal("trading on or core running after the reset")
	}
	if _, err := os.Stat(h.mgr.dexDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DEX data after the reset: %v", err)
	}
	if got := h.w.ReadInt32ConfigValueForKey(tradingAccountKey, -1); got != int32(h.acct) {
		t.Errorf("first wallet's trading account %d, want %d", got, h.acct)
	}
	if err := h.mgr.TurnOnTrading(w2.GetWalletID(), hSpend, hStartup, nil); err != nil {
		t.Fatalf("turn-on with another wallet after the reset: %v", err)
	}
	want, err := h.mgr.DEXAppSeed(w2.GetWalletID(), hSpend)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := h.mgr.dex.core.ExportSeed([]byte(hStartup)); err != nil || got != want {
		t.Errorf("core's seed after the switch is not the second wallet's (%v)", err)
	}
}

// TestTurnOnStopsResetCore: trading off with core's data kept, as the bad
// trading wallet's delete leaves it, Skarb restarted, and core running with
// no VAR wallet, as a reset's wait keeps it. A turn-on of the trading wallet,
// restored, stops that core and starts its own, with the VAR wallet on the
// trading account, and the wallet no longer reads as deleted.
func TestTurnOnStopsResetCore(t *testing.T) {
	h := newTradingHarness(t)
	if err := h.mgr.tradingOffForBadWallet(h.w.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	shutdown(h.mgr)
	dir := filepath.Dir(h.mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if deleted, err := mgr.TradingWalletDeleted(); !deleted || err != nil {
		t.Fatalf("after the delete and a restart: deleted %v, %v; want true", deleted, err)
	}
	mon.SetHostWallet(nil, nil, 0)
	running, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	w := mgr.WalletWithID(h.w.GetWalletID()).(*dcr.Asset)
	w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the restarted wallet synced", 2*time.Minute, func() bool { return w.IsSynced() })
	if err := mgr.TurnOnTrading(w.GetWalletID(), hSpend, hStartup, nil); err != nil {
		t.Fatalf("turn-on with core running: %v", err)
	}
	if mgr.dex.core == running {
		t.Error("the turn-on kept the running core, want its own")
	}
	if st := mgr.dex.core.WalletState(mon.BipID); st == nil || !st.Running {
		t.Errorf("core's VAR wallet after the turn-on: %+v, want it running", st)
	}
	if deleted, err := mgr.TradingWalletDeleted(); deleted || err != nil {
		t.Errorf("after the turn-on: deleted %v, %v; want false", deleted, err)
	}
}

// tradingOffWithOrder: a bond posted and an order on VAR/BTC booked, then the
// trading wallet deleted after it failed to load, core's data kept, and Skarb
// restarted: trading off. It returns the new Skarb, when its old core's
// connection ended, and a reset check that wants the bond, the order (its VAR
// wallet not opened: none is handed over) and the sync wait listed, core's
// BTC wallet held as not synced.
func tradingOffWithOrder(t *testing.T) (*AssetsManager, time.Time, func(what string)) {
	h := newTradingHarness(t)
	h.postBond(t)
	h.fund(t, 3, 0)
	h.settle(t)
	// No buy on the book for this sell to match.
	const rate = 1_000_000
	book, err := h.core.Book(vardexHosts[utils.Simulation], mon.BipID, btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append(book.Buys, book.Epoch...) {
		if !b.Sell && b.MsgRate >= rate {
			t.Fatalf("a buy at %d on VAR/BTC, which the test's sell at %d would match", b.MsgRate, rate)
		}
	}
	o, err := h.core.Trade([]byte(hStartup), &core.TradeForm{
		Host: vardexHosts[utils.Simulation], IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: rate,
	})
	if err != nil {
		t.Fatal(err)
	}
	restarted := false
	t.Cleanup(func() {
		if !restarted {
			cancelBooked(t, h.core, o.ID)
		}
	})
	waitFor(t, "the order booked", time.Minute, func() bool {
		ord, err := h.core.Order(o.ID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	t.Cleanup(func() {
		// The shared book: a failed run leaves the order booked until the
		// server's minute for the account to log in ends. Runs after the
		// test's own cleanups, a server start among them.
		for end := time.Now().Add(90 * time.Second); t.Failed() && time.Now().Before(end) && varBTCBooked(t) != 0; {
			time.Sleep(5 * time.Second)
		}
	})
	if err := h.mgr.tradingOffForBadWallet(h.w.GetWalletID()); err != nil {
		t.Fatal(err)
	}
	restarted = true
	shutdown(h.mgr)
	disconnected := time.Now()
	dir := filepath.Dir(h.mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}

	// The harness syncs core's BTC wallet at once: held as not synced.
	walletSynced = func(*core.WalletState) bool { return false }
	t.Cleanup(func() { walletSynced = func(st *core.WalletState) bool { return st.Synced } })
	return mgr, disconnected, func(what string) {
		t.Helper()
		_, err := mgr.CheckTradingReset(hStartup)
		var b *TradingResetBlockedError
		if !errors.As(err, &b) || !b.Syncing || len(b.Bonds) == 0 || !slices.Contains(b.NotOpened, "VAR") {
			t.Fatalf("%s: %v, want the bond, the order's VAR not opened and the sync wait", what, err)
		}
	}
}

// varBTCBooked is the number of orders the VARDEX server books on VAR/BTC,
// read through its admin tool.
func varBTCBooked(t *testing.T) int {
	t.Helper()
	home, _ := os.UserHomeDir()
	out, err := exec.Command(filepath.Join(home, "dextest", "dcrdex", "dexadm"), "market/var_btc/orderbook").Output()
	if err != nil {
		t.Fatalf("dexadm: %v", err)
	}
	var book struct{ Orders []json.RawMessage }
	if err := json.Unmarshal(out, &book); err != nil {
		t.Fatalf("dexadm's book %s: %v", out, err)
	}
	return len(book.Orders)
}

// TestTradingOffReset: with trading off and an order booked, a reset check
// keeps core running, logged out: its login sent a blind cancel for the
// order, which core did not load, and the server takes the order off the book
// once that core answers the cancel's preimage request, within 55 seconds of
// the old core's disconnect. A stopped core would leave it booked until the
// server's disconnect timeout, a minute. A check with a wrong startup
// passphrase right after the first keeps that core too, and so does a check
// 22 seconds (one and a half epochs) after the last, inside the two epochs a
// pending cancel's preimage request may take: a new core would leave such a
// request unanswered.
func TestTradingOffReset(t *testing.T) {
	mgr, disconnected, check := tradingOffWithOrder(t)
	// The server unbooks the order a minute (the harness's broadcast
	// timeout) after the connection ends, so the check must log in, and the
	// order go off the book, sooner.
	if d := time.Since(disconnected); d > 15*time.Second {
		t.Fatalf("the check starts %v after the disconnect: too late to tell the blind cancel from the server's timeout", d)
	}
	check("check")
	kept := mgr.dex.core
	if kept == nil {
		t.Fatal("core stopped by a check that listed an order, want it kept: only a running core completes its login's blind cancel")
	}
	// A turn-on waits that long before it stops the kept core.
	if e := longestEpoch(kept.Exchanges()); e == 0 || !mgr.dex.resetCancelEnd.Equal(mgr.dex.resetLogout.Add(2*e)) {
		t.Errorf("check that listed an order: cancel window until %v, logout %v, longest epoch %v; want two epochs from the logout",
			mgr.dex.resetCancelEnd, mgr.dex.resetLogout, e)
	}
	if _, err := mgr.CheckTradingReset(hStartup + "x"); err == nil {
		t.Fatal("check with a wrong startup passphrase passed")
	}
	if mgr.dex.core != kept {
		t.Fatal("a check with a wrong startup passphrase stopped the kept core, which may still owe a cancel's preimage")
	}
	time.Sleep(22*time.Second - time.Since(mgr.dex.resetLogout))
	check("check on the kept core")
	if mgr.dex.core != kept {
		t.Error("the check 1.5 epochs after the last started another core, want the kept one")
	}
	// Under three epochs, inside the minute a stopped core would leave it.
	waitFor(t, "the order off the VAR/BTC book: the check's blind cancel", time.Until(disconnected.Add(55*time.Second)), func() bool {
		return varBTCBooked(t) == 0
	})
}

// TestTradingOffResetResendsCancel: with trading off and an order booked, a
// reset check's blind cancel is lost (the server stops before the cancel's
// epoch closes), so the server still books the order when it is back. A check
// two epochs after the first restarts the kept core, whose login would not
// send the cancel again, but not with a wrong startup passphrase, and the new
// core's login does: the order goes off
// the book within 30 seconds, well before the server's start-up timeout for
// an account that does not log in.
func TestTradingOffResetResendsCancel(t *testing.T) {
	mgr, _, check := tradingOffWithOrder(t)
	// The check's login falls early in an epoch, so the server stops before
	// the cancel's epoch closes.
	const epoch = 15 * time.Second
	if into := time.Duration(time.Now().UnixMilli()) * time.Millisecond % epoch; into > time.Second {
		time.Sleep(epoch - into)
	}
	check("check")
	first := time.Now()
	dexServer(t, false)
	kept := mgr.dex.core
	if kept == nil {
		t.Fatal("core stopped by a check that listed an order, want it kept")
	}
	// Started late, so the server's minute for the account to log in ends
	// well after the second check's cancel lands.
	time.Sleep(25*time.Second - time.Since(first))
	dexServer(t, true)
	if n := varBTCBooked(t); n != 1 {
		t.Fatalf("%d orders booked on VAR/BTC after the server's restart, want the one whose cancel was lost", n)
	}
	time.Sleep(2*epoch + time.Second - time.Since(first))
	// A wrong startup passphrase keeps the kept core, its wallets syncing,
	// and leaves the window as it was: core did not log in.
	if _, err := mgr.CheckTradingReset(hStartup + "x"); err == nil {
		t.Fatal("check with a wrong startup passphrase passed")
	}
	if mgr.dex.core != kept {
		t.Fatal("a check with a wrong startup passphrase restarted the kept core, want it kept")
	}
	check("check two epochs after the first")
	if mgr.dex.core == kept {
		t.Error("the second check ran on the kept core, want a new one")
	}
	waitFor(t, "the order off the VAR/BTC book: the second check's blind cancel", 30*time.Second, func() bool {
		return varBTCBooked(t) == 0
	})
}

// TestResetBrokenWalletOrder: two orders booked on VAR/BTC, then core's BTC
// wallet broken (its database overwritten) and Skarb restarted. Trading
// starts without that wallet, core loads the orders anyway, and the reset is
// refused for them with the BTC wallet named, once, as one that did not open.
func TestResetBrokenWalletOrder(t *testing.T) {
	h := newTradingHarness(t)
	h.postBond(t)
	h.fund(t, 3, 0)
	h.fund(t, 3, 0) // a coin for each order
	h.settle(t)
	// Two orders on BTC, so the coin is named once for both.
	var ids []dex.Bytes
	stopped := false // the first core: the restarted one's cleanup cancels after it
	for _, rate := range []uint64{1_000_000, 1_100_000} {
		o, err := h.core.Trade([]byte(hStartup), &core.TradeForm{
			Host: vardexHosts[utils.Simulation], IsLimit: true, Sell: true, Base: mon.BipID, Quote: btc.BipID, Qty: 1e8, Rate: rate,
		})
		if err != nil {
			t.Fatal(err)
		}
		first := h.core
		t.Cleanup(func() {
			if !stopped {
				cancelBooked(t, first, o.ID)
			}
		})
		// Booked before the shutdown: an order still in its epoch is revoked
		// when the server gets no preimage for it.
		waitFor(t, "the order booked", time.Minute, func() bool {
			ord, err := h.core.Order(o.ID)
			return err == nil && ord.Status == order.OrderStatusBooked
		})
		ids = append(ids, o.ID)
	}
	stopped = true
	shutdown(h.mgr)
	walletDBs, _ := filepath.Glob(filepath.Join(h.mgr.dexDir(), "assetdb", "btc", "*", "wallet.db"))
	if len(walletDBs) != 1 {
		t.Fatalf("core's BTC wallet database: %v, want one", walletDBs)
	}
	if err := os.WriteFile(walletDBs[0], []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	h = h.restart(t)
	// Leave no order booked for a client that is gone.
	t.Cleanup(func() {
		for _, id := range ids {
			cancelBooked(t, h.core, id)
		}
	})
	if st := h.core.WalletState(btc.BipID); st == nil || st.Running {
		t.Fatalf("core's broken BTC wallet: %+v, want it held and not running", st)
	}
	if b := h.blocked(t, "order with core's BTC wallet broken"); !b.Booked || !slices.Equal(b.NotOpened, []string{"BTC"}) {
		t.Errorf("order with core's BTC wallet broken: %+v, want the order and BTC named as not opened", b)
	}
}
