//go:build simnetharness

// Simnet tests of the coin rules Skarb's wallet must share with the node.
// They start a monetarium-node on simnet (coinbase maturity 16), mine to a key
// the test holds, and sync a Skarb wallet to it over SPV. A test that needs
// the chain past stake validation height adds a voting wallet synced over RPC.
//
//	SKARB_SIMNET_NODE=/path/to/monetarium-node go test -tags simnetharness -run TestSimnet -v ./libwallet/
//
// The node runs with --rejectnonstd: simnet accepts non-standard transactions by
// default, so without it the node would take dust.
package libwallet_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/slog"
	vspd "github.com/decred/vspd/types/v3"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrec/secp256k1"
	"github.com/monetarium/monetarium-node/hdkeychain"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/sign"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-wallet/chain"
	"github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/p2p"
	"github.com/monetarium/monetarium-wallet/spv"
	"github.com/monetarium/monetarium-wallet/wallet"
	_ "github.com/monetarium/monetarium-wallet/wallet/drivers/bdb"
	"github.com/monetarium/monetarium-wallet/wallet/txrules"
	"github.com/monetarium/monetarium-wallet/wallet/udb"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const (
	tPass = "simnet-pass"
	// tFee is what the test's own payments pay the network, in atoms.
	tFee = 10000
)

var tParams = chaincfg.SimNetParams()

// tNode is a monetarium-node on simnet that mines to key.
type tNode struct {
	t       *testing.T
	p2pAddr string
	rpcURL  string
	key     *secp256k1.PrivateKey
	addr    stdaddr.Address
	spent   map[wire.OutPoint]bool
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func startNode(t *testing.T) *tNode {
	bin := os.Getenv("SKARB_SIMNET_NODE")
	if bin == "" {
		t.Skip("SKARB_SIMNET_NODE is not set")
	}
	key, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(
		stdaddr.Hash160(key.PubKey().SerializeCompressed()), tParams)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// The wallet's loggers are package globals: one file per test, shared by
	// its wallets.
	walletLog := filepath.Join(dir, "wallet.log")
	useWalletLog(t, walletLog)
	n := &tNode{t: t, p2pAddr: freePort(t), key: key, addr: addr, spent: map[wire.OutPoint]bool{}}
	rpcAddr := freePort(t)
	n.rpcURL = "http://" + rpcAddr
	cmd := exec.Command(bin, "--simnet", "--appdata="+dir, "--datadir="+filepath.Join(dir, "data"),
		"--logdir="+filepath.Join(dir, "logs"), "--listen="+n.p2pAddr, "--rpclisten="+rpcAddr,
		"--notls", "--rpcuser=u", "--rpcpass=p", "--rejectnonstd", "--miningaddr="+addr.String(),
		"--debuglevel=info")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
		}
		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(dir, "logs", "simnet", "monetarium.log"))
			t.Logf("node log tail:\n%s", tail(string(log), 40))
			b, _ := os.ReadFile(walletLog)
			if keep := os.Getenv("SKARB_SIMNET_LOGDIR"); keep != "" {
				_ = os.WriteFile(filepath.Join(keep, t.Name()+"-wallet.log"), b, 0o644)
			}
			t.Logf("wallet log tail:\n%s", tail(string(b), 80))
		}
	})
	waitFor(t, "node RPC", 30*time.Second, func() bool {
		_, err := n.call("getblockcount")
		return err == nil
	})
	return n
}

func tail(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// rpcClient bounds each call: past stake validation height generate waits for
// votes, and would hang if none came.
var rpcClient = &http.Client{Timeout: 2 * time.Minute}

func (n *tNode) call(method string, params ...any) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "1.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", n.rpcURL, bytes.NewReader(body))
	req.SetBasicAuth("u", "p")
	resp, err := rpcClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	if r.Error != nil {
		return nil, fmt.Errorf("%s: %s", method, r.Error.Message)
	}
	return r.Result, nil
}

func (n *tNode) mustCall(method string, params ...any) json.RawMessage {
	n.t.Helper()
	res, err := n.call(method, params...)
	if err != nil {
		n.t.Fatal(err)
	}
	return res
}

func (n *tNode) height() int32 {
	var h int32
	_ = json.Unmarshal(n.mustCall("getblockcount"), &h)
	return h
}

func (n *tNode) mine(blocks int) {
	n.t.Helper()
	n.mustCall("generate", blocks)
}

// mineTx mines until a block holds the transaction, and returns its height.
// The node's block template can lag its mempool, so one block may not.
func (n *tNode) mineTx(hash string) int32 {
	n.t.Helper()
	for i := 0; i < 5; i++ {
		var hashes []string
		_ = json.Unmarshal(n.mustCall("generate", 1), &hashes)
		var blk struct {
			Height int32
			Tx     []string
			STx    []string
		}
		_ = json.Unmarshal(n.mustCall("getblock", hashes[0], true, false), &blk)
		for _, h := range append(blk.Tx, blk.STx...) {
			if h == hash {
				return blk.Height
			}
		}
	}
	n.t.Fatalf("%s not mined in 5 blocks", hash)
	return 0
}

// matureCoinbase returns an unspent coinbase output paying n.addr that is past
// coinbase maturity, and its value.
func (n *tNode) matureCoinbase() (wire.OutPoint, int64) {
	n.t.Helper()
	tip := n.height()
	for h := int32(1); h <= tip-int32(tParams.CoinbaseMaturity); h++ {
		var hash string
		_ = json.Unmarshal(n.mustCall("getblockhash", h), &hash)
		var blk struct {
			RawTx []struct {
				Txid string
				Vout []struct {
					Value        float64
					N            uint32
					ScriptPubKey struct{ Addresses []string }
				}
			}
		}
		if err := json.Unmarshal(n.mustCall("getblock", hash, true, true), &blk); err != nil {
			n.t.Fatal(err)
		}
		cb := blk.RawTx[0]
		for _, out := range cb.Vout {
			// Block 1 pays nothing: simnet has no premine.
			if out.Value == 0 || len(out.ScriptPubKey.Addresses) != 1 ||
				out.ScriptPubKey.Addresses[0] != n.addr.String() {
				continue
			}
			txh, _ := chainhash.NewHashFromStr(cb.Txid)
			op := wire.OutPoint{Hash: *txh, Index: out.N, Tree: wire.TxTreeRegular}
			if n.spent[op] {
				continue
			}
			n.spent[op] = true
			return op, int64(math.Round(out.Value * 1e8))
		}
	}
	n.t.Fatalf("no mature coinbase output left at height %d", tip)
	return wire.OutPoint{}, 0
}

// pay sends amount atoms to addr from a mature coinbase output, with the given
// expiry (0 for none), and returns the transaction. The rest of the coinbase
// output, less tFee, goes back to the node's key.
func (n *tNode) pay(addr string, amount int64, expiry uint32) *wire.MsgTx {
	n.t.Helper()
	to, err := stdaddr.DecodeAddress(addr, tParams)
	if err != nil {
		n.t.Fatal(err)
	}
	op, value := n.matureCoinbase()
	tx := wire.NewMsgTx()
	tx.Expiry = expiry
	tx.AddTxIn(wire.NewTxIn(&op, value, nil))
	_, toScript := to.PaymentScript()
	tx.AddTxOut(wire.NewTxOut(amount, toScript))
	_, ownScript := n.addr.PaymentScript()
	tx.AddTxOut(wire.NewTxOut(value-amount-tFee, ownScript))
	sig, err := sign.SignatureScript(tx, 0, ownScript, txscript.SigHashAll,
		n.key.Serialize(), dcrec.STEcdsaSecp256k1, true)
	if err != nil {
		n.t.Fatal(err)
	}
	tx.TxIn[0].SignatureScript = sig
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		n.t.Fatal(err)
	}
	n.mustCall("sendrawtransaction", hex.EncodeToString(buf.Bytes()))
	return tx
}

// rawTx returns the node's copy of a transaction, from its mempool or a block.
func (n *tNode) rawTx(hash string) (*wire.MsgTx, error) {
	res, err := n.call("getrawtransaction", hash, 0)
	if err != nil {
		return nil, err
	}
	var s string
	_ = json.Unmarshal(res, &s)
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	tx := new(wire.MsgTx)
	return tx, tx.Deserialize(bytes.NewReader(b))
}

// heldTx waits for the node to hold a transaction the wallet published. Over
// SPV the wallet sends it and the node takes it asynchronously, after the
// wallet's call returns; a rejected one never arrives.
func (n *tNode) heldTx(hash string) (*wire.MsgTx, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		tx, err := n.rawTx(hash)
		if err == nil || time.Now().After(deadline) {
			return tx, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// useWalletLog sends the wallet's log subsystems, as the app names them, to
// file at debug level.
func useWalletLog(t *testing.T, file string) {
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	backend := slog.NewBackend(f)
	logger := func(tag string) slog.Logger {
		l := backend.Logger(tag)
		l.SetLevel(slog.LevelDebug)
		return l
	}
	dcr.UseLogger(logger("MON"))
	p2p.UseLogger(logger("SYNC"))
	spv.UseLogger(logger("MON-S"))
	udb.UseLogger(logger("WLLT"))
	wallet.UseLogger(logger("WALL"))
	chain.UseLogger(logger("CHAIN"))
}

// newSkarbWallet creates a Skarb wallet on simnet and syncs it over SPV with
// the node as its only peer.
func newSkarbWallet(t *testing.T, n *tNode) *dcr.Asset {
	t.Helper()
	dir := t.TempDir()
	mgr, err := libwallet.NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	w, err := mgr.CreateNewDCRWallet("simnet", tPass, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	asset := w.(*dcr.Asset)
	asset.SetStringConfigValueForKey(sharedW.SpvPersistentPeerAddressesConfigKey, n.p2pAddr)
	if err := asset.SpvSync(); err != nil {
		t.Fatal(err)
	}
	n.syncedTo(t, asset)
	return asset
}

// syncedTo waits until the wallet has synced to the node's tip.
func (n *tNode) syncedTo(t *testing.T, asset *dcr.Asset) {
	t.Helper()
	tip := n.height()
	waitFor(t, fmt.Sprintf("wallet synced to %d", tip), 60*time.Second, func() bool {
		return asset.IsSynced() && asset.GetBestBlockHeight() >= tip
	})
}

// minedIn waits until the wallet has the transaction mined.
func minedIn(t *testing.T, asset *dcr.Asset, hash string) {
	t.Helper()
	waitFor(t, "wallet sees "+hash+" mined", 30*time.Second, func() bool {
		tx, err := asset.GetTransactionRaw(hash)
		return err == nil && tx.BlockHeight > 0
	})
}

func address(t *testing.T, asset *dcr.Asset) string {
	t.Helper()
	a, err := asset.CurrentAddress(0)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestSimnetHarness checks the harness itself: a payment from the node's key
// reaches the Skarb wallet.
func TestSimnetHarness(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.CoinbaseMaturity) + 4)
	asset := newSkarbWallet(t, n)
	tx := n.pay(address(t, asset), 5e8, 0)
	n.mineTx(tx.TxHash().String())
	minedIn(t, asset, tx.TxHash().String())
}

// fund pays amount atoms to the wallet, with the given expiry (0 for none),
// and mines it to the wallet's required confirmations. It returns the paid
// outpoint.
func (n *tNode) fund(t *testing.T, asset *dcr.Asset, amount int64, expiry uint32) wire.OutPoint {
	t.Helper()
	tx := n.pay(address(t, asset), amount, expiry)
	hash := tx.TxHash()
	n.mineTx(hash.String())
	n.mine(int(asset.RequiredConfirmations()) - 1)
	n.syncedTo(t, asset)
	minedIn(t, asset, hash.String())
	return wire.OutPoint{Hash: hash, Index: 0, Tree: wire.TxTreeRegular}
}

// spends reports whether tx spends op.
func spends(tx *wire.MsgTx, op wire.OutPoint) bool {
	for _, in := range tx.TxIn {
		if in.PreviousOutPoint.Hash == op.Hash && in.PreviousOutPoint.Index == op.Index {
			return true
		}
	}
	return false
}

// ticketAndSplit returns a purchased ticket and the transaction that funds it.
func (n *tNode) ticketAndSplit(t *testing.T, hash *chainhash.Hash) (ticket, split *wire.MsgTx) {
	t.Helper()
	// Over SPV the node rejects silently, so a purchase the wallet reports
	// may never reach the node.
	ticket, err := n.heldTx(hash.String())
	if err != nil {
		t.Fatalf("the node does not hold ticket %s: %v", hash, err)
	}
	split, err = n.heldTx(ticket.TxIn[0].PreviousOutPoint.Hash.String())
	if err != nil {
		t.Fatalf("the node does not hold the split of ticket %s: %v", hash, err)
	}
	return ticket, split
}

// nodeIsDust is the node's dust rule for a VAR output (isDust in the node's
// internal/mempool/policy.go at v1.3.15), at its default relay fee. It is
// written out here so the test does not take the wallet's own rule as the
// oracle.
func nodeIsDust(out *wire.TxOut) bool {
	totalSize := out.SerializeSize() + 165
	const minRelayTxFee = 1e4 // the node's mempool.DefaultMinRelayTxFee
	return out.Value*1000/(3*int64(totalSize)) < minRelayTxFee
}

// noDust fails if any VAR output of tx that pays a script is dust by the
// node's rule. The node runs with --rejectnonstd and has already accepted tx;
// this names the output if it did not.
func noDust(t *testing.T, what string, tx *wire.MsgTx) {
	t.Helper()
	for i, out := range tx.TxOut {
		if out.CoinType != 0 || len(out.PkScript) == 0 || out.PkScript[0] == txscript.OP_RETURN {
			continue
		}
		if nodeIsDust(out) {
			t.Errorf("%s %s: output %d of %d atoms is dust", what, tx.TxHash(), i, out.Value)
		}
	}
}

// TestSimnetMaturity: an output of a transaction with an expiry is not spent
// before coinbase maturity by a ticket purchase, which uses the wallet's own
// input selection. The purchase is refused when that output is the only coin,
// and funded from the other coin when there is one.
func TestSimnetMaturity(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	expiry := uint32(n.height()) + 500

	only := newSkarbWallet(t, n)
	n.fund(t, only, 10e8, expiry)
	_, err := only.PurchaseTickets(0, 1, "", tPass, nil)
	if !errors.Is(err, errors.InsufficientBalance) {
		t.Fatalf("purchase from an immature expiry output: err = %v, want insufficient balance", err)
	}

	both := newSkarbWallet(t, n)
	immature := n.fund(t, both, 10e8, expiry)
	n.fund(t, both, 10e8, 0)
	hashes, err := both.PurchaseTickets(0, 1, "", tPass, nil)
	if err != nil {
		t.Fatalf("purchase with a mature coin available: %v", err)
	}
	ticket, split := n.ticketAndSplit(t, hashes[0])
	if spends(ticket, immature) || spends(split, immature) {
		t.Fatalf("ticket %s spends the immature expiry output %v", ticket.TxHash(), immature)
	}
}

// dustChange sits between the old copy's dust threshold for a P2PKH output at
// the default relay fee (6030 atoms: it left out the coin-type byte) and the
// node's (6060). The copy kept such change; the node rejects it.
const dustChange = 6045

// TestSimnetDustSend: a send whose change would be dustChange carries no dust
// change, and the node accepts it.
func TestSimnetDustSend(t *testing.T) {
	n := startNode(t)
	_, p2pkh := n.addr.PaymentScript()
	if !nodeIsDust(wire.NewTxOut(dustChange, p2pkh)) {
		t.Fatalf("dustChange %d is not dust to the node", int64(dustChange))
	}
	n.mine(int(tParams.CoinbaseMaturity) + 4)
	w := newSkarbWallet(t, n)
	const in = 1e8
	n.fund(t, w, in, 0)
	dest := n.addr.String()

	// The fee of a one-input send with change does not depend on the amount.
	if err := w.NewUnsignedTx(0, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.AddSendDestination(0, dest, in/2, false); err != nil {
		t.Fatal(err)
	}
	est, err := w.EstimateFeeAndSize()
	if err != nil {
		t.Fatal(err)
	}
	amount := in - est.Fee.UnitValue - dustChange

	// 15 atoms less to the payee must leave change of 6060, the smallest the
	// node keeps: the estimate hits the window and does not undershoot it.
	if err := w.NewUnsignedTx(0, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.AddSendDestination(0, dest, amount-15, false); err != nil {
		t.Fatal(err)
	}
	if est, err := w.EstimateFeeAndSize(); err != nil {
		t.Fatal(err)
	} else if est.Change == nil || est.Change.UnitValue != dustChange+15 {
		t.Fatalf("change at %d atoms less = %v, want %d", 15, est.Change, int64(dustChange+15))
	}

	if err := w.NewUnsignedTx(0, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.AddSendDestination(0, dest, amount, false); err != nil {
		t.Fatal(err)
	}
	hash, err := w.Broadcast(tPass, "")
	if err != nil {
		t.Fatalf("send with %d atoms of would-be change: %v", int64(dustChange), err)
	}
	if !w.IsLocked() {
		t.Error("wallet left unlocked after a send")
	}
	// Over SPV the node rejects silently, so check it holds the send.
	tx, err := n.heldTx(hash)
	if err != nil {
		t.Fatalf("the node does not hold send %s: %v", hash, err)
	}
	noDust(t, "send", tx)
	// The would-be change went to the fee.
	if len(tx.TxOut) != 1 {
		t.Fatalf("send %s has %d outputs, want the payment only", hash, len(tx.TxOut))
	}
}

// splitTake buys a solo ticket from a wallet whose only coin is in atoms, and
// returns what the split takes from that coin besides change, at the ticket
// price it returns.
func (n *tNode) splitTake(t *testing.T) (taken, price int64) {
	t.Helper()
	const in = 1e8
	w := newSkarbWallet(t, n)
	coin := n.fund(t, w, in, 0)
	p, err := w.TicketPrice()
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := w.PurchaseTickets(0, 1, "", tPass, nil)
	if err != nil {
		t.Fatal(err)
	}
	ticket, split := n.ticketAndSplit(t, hashes[0])
	if len(split.TxIn) != 1 || !spends(split, coin) {
		t.Fatalf("split %s has %d inputs, want only %v", split.TxHash(), len(split.TxIn), coin)
	}
	var change int64 = -1
	for i, out := range split.TxOut {
		if !spends(ticket, wire.OutPoint{Hash: split.TxHash(), Index: uint32(i)}) {
			change = out.Value
		}
	}
	if change < 0 {
		t.Fatalf("split %s has no change", split.TxHash())
	}
	return in - change, p.TicketPrice
}

// fundAtPrice funds a wallet with amount, corrected for the ticket price having
// moved from price, and fails if the price moves while it is funded.
func (n *tNode) fundAtPrice(t *testing.T, w *dcr.Asset, amount, price int64) {
	t.Helper()
	before, err := w.TicketPrice()
	if err != nil {
		t.Fatal(err)
	}
	n.fund(t, w, amount+before.TicketPrice-price, 0)
	after, err := w.TicketPrice()
	if err != nil {
		t.Fatal(err)
	}
	if after.TicketPrice != before.TicketPrice {
		t.Fatalf("ticket price moved from %d to %d while the wallet was funded", before.TicketPrice, after.TicketPrice)
	}
}

// TestSimnetDustTicket: a ticket purchase whose split change would be
// dustChange carries no dust change, and the node accepts it.
func TestSimnetDustTicket(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	taken, price := n.splitTake(t)

	w := newSkarbWallet(t, n)
	n.fundAtPrice(t, w, taken+dustChange, price)
	hashes, err := w.PurchaseTickets(0, 1, "", tPass, nil)
	if err != nil {
		t.Fatalf("purchase with %d atoms of would-be split change: %v", int64(dustChange), err)
	}
	ticket, split := n.ticketAndSplit(t, hashes[0])
	noDust(t, "split", split)
	// The would-be change went to the fee: every split output funds the
	// ticket. A change output here would mean the input missed dustChange.
	for i, out := range split.TxOut {
		if !spends(ticket, wire.OutPoint{Hash: split.TxHash(), Index: uint32(i)}) {
			t.Fatalf("split %s has change of %d atoms, want none", split.TxHash(), out.Value)
		}
	}
}

// fakeVSP answers the vspd API v3 calls a ticket purchase makes, with signed
// replies. It quotes the fee its quote function gives for the ticket's split,
// and hands each fee tx it is paid to the node, as a VSP would once the
// ticket confirms.
type fakeVSP struct {
	t    *testing.T
	n    *tNode
	url  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey

	mu sync.Mutex
	// quote is given the smallest split output the ticket does not spend:
	// past stake validation height, with change well above it, the output
	// the split carries for the fee. It is 0 when there is none.
	quote  func(feeOut int64) int64
	feeTx  map[string]*wire.MsgTx // by ticket hash
	feeErr map[string]error       // the node's answer to the fee tx
	// onPayFee, when set, runs before a fee tx is taken.
	onPayFee func()
	// onVote, when set, runs before vote choices are taken.
	onVote func()
	// known is the tickets given a fee address. As with vspd, a ticketstatus
	// for another one is an error.
	known map[string]bool
	// failing is the endpoint that answers with an internal error, if any.
	failing string
	calls   map[string]bool // the endpoints asked
}

func newFakeVSP(t *testing.T, n *tNode) *fakeVSP {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	v := &fakeVSP{t: t, n: n, pub: pub, priv: priv,
		feeTx: map[string]*wire.MsgTx{}, feeErr: map[string]error{}, known: map[string]bool{}, calls: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/vspinfo", func(w http.ResponseWriter, r *http.Request) {
		// At simnet's ticket price a 2% estimate leaves the split's fee
		// output dust, and the wallet then funds the fee from another coin.
		v.reply(w, vspd.VspInfoResponse{APIVersions: []int64{3}, Timestamp: time.Now().Unix(),
			PubKey: pub, FeePercentage: 100, Network: tParams.Name, VspdVersion: "test"})
	})
	mux.HandleFunc("/api/v3/feeaddress", func(w http.ResponseWriter, r *http.Request) {
		body := v.body(r)
		var req vspd.FeeAddressRequest
		_ = json.Unmarshal(body, &req)
		if v.refused(w, "feeaddress") {
			return
		}
		v.mu.Lock()
		held := v.feeTx[req.TicketHash] != nil
		v.known[req.TicketHash] = true
		v.mu.Unlock()
		if held {
			v.replyErr(w, vspd.ErrFeeAlreadyReceived)
			return
		}
		split, ticket := decodeTx(t, req.ParentHex), decodeTx(t, req.TicketHex)
		var feeOut int64
		for i, out := range split.TxOut {
			if !spends(ticket, wire.OutPoint{Hash: split.TxHash(), Index: uint32(i)}) &&
				(feeOut == 0 || out.Value < feeOut) {
				feeOut = out.Value
			}
		}
		v.mu.Lock()
		fee := v.quote(feeOut)
		v.mu.Unlock()
		v.reply(w, vspd.FeeAddressResponse{Timestamp: time.Now().Unix(), FeeAddress: n.addr.String(),
			FeeAmount: fee, Expiration: time.Now().Add(time.Hour).Unix(), Request: body})
	})
	mux.HandleFunc("/api/v3/payfee", func(w http.ResponseWriter, r *http.Request) {
		body := v.body(r)
		var req vspd.PayFeeRequest
		_ = json.Unmarshal(body, &req)
		if v.refused(w, "payfee") {
			return
		}
		tx := decodeTx(t, req.FeeTx)
		v.mu.Lock()
		onPayFee := v.onPayFee
		v.mu.Unlock()
		if onPayFee != nil {
			onPayFee()
		}
		_, err := n.call("sendrawtransaction", req.FeeTx)
		if err != nil {
			// A retry may post the same fee tx again; the node holding it is
			// what counts.
			if _, held := n.rawTx(tx.TxHash().String()); held == nil {
				err = nil
			}
		}
		v.mu.Lock()
		if old := v.feeTx[req.TicketHash]; old != nil && old.TxHash() != tx.TxHash() {
			t.Errorf("ticket %s: the fee tx changed", req.TicketHash)
		}
		v.feeTx[req.TicketHash] = tx
		v.feeErr[req.TicketHash] = err
		v.mu.Unlock()
		v.reply(w, vspd.PayFeeResponse{Timestamp: time.Now().Unix(), Request: body})
	})
	mux.HandleFunc("/api/v3/ticketstatus", func(w http.ResponseWriter, r *http.Request) {
		body := v.body(r)
		var req vspd.TicketStatusRequest
		_ = json.Unmarshal(body, &req)
		if v.refused(w, "ticketstatus") {
			return
		}
		v.mu.Lock()
		tx, known := v.feeTx[req.TicketHash], v.known[req.TicketHash]
		v.mu.Unlock()
		if !known {
			v.replyErr(w, vspd.ErrUnknownTicket)
			return
		}
		resp := vspd.TicketStatusResponse{Timestamp: time.Now().Unix(), FeeTxStatus: "none", Request: body}
		if tx != nil {
			// As vspd answers until the ticket has its confirmations.
			resp.FeeTxStatus, resp.FeeTxHash = "received", tx.TxHash().String()
		}
		v.reply(w, resp)
	})
	mux.HandleFunc("/api/v3/setvotechoices", func(w http.ResponseWriter, r *http.Request) {
		body := v.body(r)
		v.mu.Lock()
		onVote := v.onVote
		v.mu.Unlock()
		if onVote != nil {
			onVote()
		}
		v.reply(w, vspd.SetVoteChoicesResponse{Timestamp: time.Now().Unix(), Request: body})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	v.url = srv.URL
	return v
}

func decodeTx(t *testing.T, s string) *wire.MsgTx {
	b, _ := hex.DecodeString(s)
	tx := new(wire.MsgTx)
	if err := tx.Deserialize(bytes.NewReader(b)); err != nil {
		t.Errorf("decode tx: %v", err)
	}
	return tx
}

func (v *fakeVSP) body(r *http.Request) []byte {
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r.Body)
	return buf.Bytes()
}

func (v *fakeVSP) reply(w http.ResponseWriter, resp any) {
	b, _ := json.Marshal(resp)
	w.Header().Set("VSP-Server-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(v.priv, b)))
	_, _ = w.Write(b)
}

func (v *fakeVSP) replyErr(w http.ResponseWriter, code vspd.ErrorCode) {
	b, _ := json.Marshal(vspd.ErrorResponse{Code: code, Message: code.DefaultMessage()})
	w.WriteHeader(code.HTTPStatus())
	_, _ = w.Write(b)
}

// refused records a request to the endpoint, and answers it with an error if
// the endpoint is the failing one.
func (v *fakeVSP) refused(w http.ResponseWriter, endpoint string) bool {
	v.mu.Lock()
	v.calls[endpoint] = true
	failing := v.failing == endpoint
	v.mu.Unlock()
	if failing {
		v.replyErr(w, vspd.ErrInternalError)
	}
	return failing
}

// asked reports whether the endpoint got a request.
func (v *fakeVSP) asked(endpoint string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls[endpoint]
}

func (v *fakeVSP) setFailing(endpoint string) {
	v.mu.Lock()
	v.failing = endpoint
	v.mu.Unlock()
}

func (v *fakeVSP) setQuote(quote func(feeOut int64) int64) {
	v.mu.Lock()
	v.quote = quote
	v.mu.Unlock()
}

func (v *fakeVSP) setFee(fee int64) {
	v.setQuote(func(int64) int64 { return fee })
}

// paid returns the fee tx paid for a ticket and the node's answer to it.
func (v *fakeVSP) paid(t *testing.T, ticket *chainhash.Hash) (*wire.MsgTx, error) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	tx, ok := v.feeTx[ticket.String()]
	if !ok {
		t.Fatalf("no fee paid for ticket %s", ticket)
	}
	return tx, v.feeErr[ticket.String()]
}

// TestSimnetDustVSPFee: a VSP fee tx whose change would be dustChange carries
// no dust change, and the node accepts it.
//
// Below stake validation height the wallet's fee estimate is 0, so the split
// carries no fee output and the fee tx is funded from another mined coin.
// Each case buys a VSP ticket from a wallet whose only coin funds the split
// exactly, which leaves the fee unpaid; it then funds one coin for the fee and
// has Skarb retry the payment. A first case measures the fee tx's miner fee.
func TestSimnetDustVSPFee(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	taken, price := n.splitTake(t)
	v := newFakeVSP(t, n)
	const vspFee = 10000
	v.setFee(vspFee)
	_, vspScript := n.addr.PaymentScript()

	payFee := func(feeCoin int64) (*wire.MsgTx, error) {
		t.Helper()
		w := newSkarbWallet(t, n)
		n.fundAtPrice(t, w, taken, price)
		// The fee is expected to fail here: the wallet has no coin for it.
		hashes, err := w.PurchaseTickets(0, 1, v.url, tPass, v.pub)
		if len(hashes) != 1 {
			t.Fatalf("VSP purchase returned %d tickets, want 1: %v", len(hashes), err)
		}
		n.fund(t, w, feeCoin, 0)
		if err := w.UnlockWallet(tPass); err != nil {
			t.Fatal(err)
		}
		defer w.LockWallet()
		// Skarb's retry pays: this call, or the one the unlock starts, which
		// this call waits for. The wallet's own scheduled retry comes later.
		if err := w.ProcessUnpaidVSPTickets(); err != nil {
			t.Fatalf("ProcessUnpaidVSPTickets: %v", err)
		}
		return v.paid(t, hashes[0])
	}

	const calCoin = 1e8
	cal, err := payFee(calCoin)
	if err != nil {
		t.Fatalf("calibration fee tx %s: %v", cal.TxHash(), err)
	}
	if len(cal.TxIn) != 1 || cal.TxIn[0].ValueIn != calCoin || len(cal.TxOut) != 2 {
		t.Fatalf("calibration fee tx %s: %d inputs, %d outputs, want one coin of %d and change",
			cal.TxHash(), len(cal.TxIn), len(cal.TxOut), int64(calCoin))
	}
	var change int64
	for _, out := range cal.TxOut {
		if !bytes.Equal(out.PkScript, vspScript) {
			change = out.Value
		}
	}
	minerFee := calCoin - vspFee - change

	feeTx, err := payFee(vspFee + minerFee + dustChange)
	if err != nil {
		t.Fatalf("fee tx %s with %d atoms of would-be change: the node rejects it: %v",
			feeTx.TxHash(), int64(dustChange), err)
	}
	noDust(t, "VSP fee tx", feeTx)
	if len(feeTx.TxOut) != 1 {
		t.Fatalf("VSP fee tx %s has %d outputs, want the fee only", feeTx.TxHash(), len(feeTx.TxOut))
	}
}

// TestSimnetTicketBuyerLock: a ticket buyer stopped while its purchase, or a
// manual one, is still paying the VSP fee leaves the wallet unlocked until that
// purchase ends, and locked after.
func TestSimnetTicketBuyerLock(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	v := newFakeVSP(t, n)
	v.setFee(10000)

	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%v", manual), func(t *testing.T) {
			w := newSkarbWallet(t, n)
			const coin = 1e8
			n.fund(t, w, coin, 0) // the split's
			n.fund(t, w, coin, 0) // the fee's
			p, err := w.TicketPrice()
			if err != nil {
				t.Fatal(err)
			}
			keep := 2*int64(coin) - p.TicketPrice*3/2 // leaves one ticket to buy
			if manual {
				keep = 2 * coin // leaves none
			}
			w.SetAutoTicketsBuyerConfig(v.url, 0, keep)

			paying, pay := make(chan struct{}, 10), make(chan struct{})
			payNow := sync.OnceFunc(func() { close(pay) })
			defer payNow()
			v.mu.Lock()
			v.onPayFee = func() { paying <- struct{}{}; <-pay }
			before := len(v.feeTx)
			v.mu.Unlock()

			if !w.IsLocked() {
				t.Fatal("wallet unlocked before the test")
			}
			if err := w.StartTicketBuyer(tPass); err != nil {
				t.Fatal(err)
			}
			bought := make(chan error, 1)
			if manual {
				go func() {
					_, err := w.PurchaseTickets(0, 1, v.url, tPass, v.pub)
					bought <- err
				}()
			} else {
				bought <- nil
			}
			waitFor(t, "VSP fee sent", 60*time.Second, func() bool {
				if !manual {
					n.mine(1) // the buyer buys at a new block
				}
				select {
				case <-paying:
					return true
				case <-time.After(2 * time.Second):
					return false
				}
			})
			if err := w.StopAutoTicketsPurchase(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Second) // an idle run ends well within it
			if w.IsLocked() {
				t.Error("wallet locked with a VSP fee being paid")
			}
			payNow()
			if err := <-bought; err != nil {
				t.Errorf("manual purchase: %v", err)
			}
			// The stopped run may have asked before the fee was paid; it asks
			// again after a minute.
			waitFor(t, "wallet locked", 90*time.Second, w.IsLocked)
			v.mu.Lock()
			defer v.mu.Unlock()
			if got := len(v.feeTx) - before; got != 1 {
				t.Errorf("%d VSP fees paid, want 1", got)
			}
			for ticket, err := range v.feeErr {
				if err != nil {
					t.Errorf("fee of ticket %s: the node rejects it: %v", ticket, err)
				}
			}
		})
	}
}

// TestSimnetTicketLock: a manual purchase locks the wallet again only if it had
// unlocked it, and a ticket buyer whose run ends by itself locks the wallet and
// is no longer active.
func TestSimnetTicketLock(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	w := newSkarbWallet(t, n)
	n.fund(t, w, 1e8, 0)
	n.fund(t, w, 1e8, 0)
	buy := func() {
		t.Helper()
		if _, err := w.PurchaseTickets(0, 1, "", tPass, nil); err != nil {
			t.Fatal(err)
		}
	}
	buy()
	if !w.IsLocked() {
		t.Error("wallet left unlocked after a purchase unlocked it")
	}
	if err := w.UnlockWallet(tPass); err != nil {
		t.Fatal(err)
	}
	buy()
	if w.IsLocked() {
		t.Error("a purchase locked a wallet it had not unlocked")
	}
	w.LockWallet()

	w.SetAutoTicketsBuyerConfig("", 99, 0) // no such account: the run fails at a new block
	if err := w.StartTicketBuyer(tPass); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run's end", 60*time.Second, func() bool {
		n.mine(1)
		time.Sleep(time.Second)
		return !w.IsAutoTicketsPurchaseActive()
	})
	waitFor(t, "wallet locked", 10*time.Second, w.IsLocked)
}

// TestSimnetVSPFeeHold: when the VSP fee of a ticket buyer's ticket fails, the
// wallet stays unlocked after the buyer's stop, so that its own retry pays the
// fee, and is locked once the VSP has it.
func TestSimnetVSPFeeHold(t *testing.T) {
	for _, failing := range []string{"feeaddress", "payfee"} {
		t.Run(failing, func(t *testing.T) {
			t.Parallel()
			n := startNode(t)
			n.mine(int(tParams.StakeEnabledHeight) + 4)
			v := newFakeVSP(t, n)
			v.setFee(10000)
			v.setFailing(failing)
			w := newSkarbWallet(t, n)
			const coin = 1e8
			n.fund(t, w, coin, 0) // the split's
			n.fund(t, w, coin, 0) // the fee's
			n.fund(t, w, coin, 0) // the send's
			p, err := w.TicketPrice()
			if err != nil {
				t.Fatal(err)
			}
			w.SetAutoTicketsBuyerConfig(v.url, 0, 3*int64(coin)-p.TicketPrice*3/2) // leaves one ticket to buy
			if err := w.StartTicketBuyer(tPass); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "a failed fee", 120*time.Second, func() bool {
				n.mine(1) // the buyer buys at a new block
				time.Sleep(2 * time.Second)
				return v.asked(failing)
			})
			if err := w.StopAutoTicketsPurchase(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(75 * time.Second) // past the first time the wait asks again
			if w.IsLocked() {
				t.Fatal("wallet locked with a VSP fee unpaid")
			}
			if err := w.NewUnsignedTx(0, nil); err != nil {
				t.Fatal(err)
			}
			if err := w.AddSendDestination(0, n.addr.String(), 1e6, false); err != nil {
				t.Fatal(err)
			}
			for _, pass := range []string{"wrong pass", tPass + " "} { // a send takes the passphrase as typed
				if _, err := w.Broadcast(pass, ""); err == nil || err.Error() != utils.ErrInvalidPassphrase {
					t.Errorf("send with passphrase %q: %v", pass, err)
				}
			}
			if w.IsLocked() {
				t.Fatal("a send with a wrong passphrase locked the wallet")
			}
			v.setFailing("")
			// The wallet retries within 2 minutes while the ticket is unmined.
			waitFor(t, "the fee paid", 5*time.Minute, func() bool {
				v.mu.Lock()
				defer v.mu.Unlock()
				return len(v.feeTx) == 1
			})
			v.mu.Lock()
			for ticket, err := range v.feeErr {
				if err != nil {
					t.Errorf("fee tx of ticket %s: %v", ticket, err)
				}
			}
			v.mu.Unlock()
			waitFor(t, "wallet locked", 90*time.Second, w.IsLocked) // asked every minute
		})
	}
}

// TestSimnetManualFeeNoHold: a manual purchase whose VSP fee failed locks the
// wallet at once, and its fee does not keep the wallet unlocked after a ticket
// buyer's run either.
func TestSimnetManualFeeNoHold(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	v := newFakeVSP(t, n)
	v.setFee(10000)
	v.setFailing("payfee")
	w := newSkarbWallet(t, n)
	n.fund(t, w, 1e8, 0) // the split's
	n.fund(t, w, 1e8, 0) // the fee's
	if hashes, err := w.PurchaseTickets(0, 1, v.url, tPass, v.pub); len(hashes) != 1 || err == nil {
		t.Fatalf("%d tickets bought, error %v, want 1 with its fee failed", len(hashes), err)
	}
	if !w.IsLocked() {
		t.Error("wallet left unlocked by a manual purchase whose fee failed")
		w.LockWallet()
	}
	w.SetAutoTicketsBuyerConfig("", 0, 1e12) // buys nothing
	if err := w.StartTicketBuyer(tPass); err != nil {
		t.Fatal(err)
	}
	if err := w.StopAutoTicketsPurchase(); err != nil {
		t.Fatal(err)
	}
	client, err := w.VSPClient(0, v.url, v.pub)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(client.TrackedTickets()); got != 1 {
		t.Fatalf("%d fees being retried, want the manual purchase's", got)
	}
	waitFor(t, "wallet locked", 20*time.Second, w.IsLocked)
}

// TestSimnetVoteChoiceLock: a vote choice sent to a VSP locks the wallet it
// unlocked, but not under a ticket buyer started meanwhile.
func TestSimnetVoteChoiceLock(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	v := newFakeVSP(t, n)
	v.setFee(10000)
	w := newSkarbWallet(t, n)
	n.fund(t, w, 1e8, 0) // the split's
	n.fund(t, w, 1e8, 0) // the fee's
	hashes, err := w.PurchaseTickets(0, 1, v.url, tPass, v.pub)
	if err != nil {
		t.Fatal(err)
	}
	_, agendas := wallet.CurrentAgendas(tParams)
	vote := func(onVote func()) {
		t.Helper()
		sent := false
		v.mu.Lock()
		v.onVote = func() { sent = true; onVote() }
		v.mu.Unlock()
		if err := w.SetVoteChoiceWithPassphrase(agendas[0].Vote.Id, "yes", hashes[0].String(), tPass); err != nil {
			t.Fatal(err)
		}
		if !sent {
			t.Fatal("the VSP got no vote choice")
		}
	}
	vote(func() {})
	if !w.IsLocked() {
		t.Error("wallet left unlocked after a vote choice")
		w.LockWallet()
	}
	w.SetAutoTicketsBuyerConfig("", 0, 1e12) // buys nothing
	vote(func() {
		if err := w.StartTicketBuyer(tPass); err != nil {
			t.Error(err)
		}
	})
	if w.IsLocked() {
		t.Error("a vote choice locked the wallet under the ticket buyer")
	}
	if err := w.StopAutoTicketsPurchase(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "wallet locked", 20*time.Second, w.IsLocked)
}

// TestSimnetVSPFeeAccount: the recovery an unlock starts pays a ticket's VSP
// fee from the account that bought the ticket, not from the ticket buyer's.
func TestSimnetVSPFeeAccount(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	v := newFakeVSP(t, n)
	v.setFee(10000)
	w := newSkarbWallet(t, n)
	acct, err := w.CreateNewAccount("second", tPass)
	if err != nil {
		t.Fatal(err)
	}
	fundSecond := func() {
		t.Helper()
		addr, err := w.CurrentAddress(acct)
		if err != nil {
			t.Fatal(err)
		}
		tx := n.pay(addr, 1e8, 0)
		hash := tx.TxHash()
		n.mineTx(hash.String())
		n.mine(int(w.RequiredConfirmations()) - 1)
		n.syncedTo(t, w)
		minedIn(t, w, hash.String())
	}
	other := n.fund(t, w, 1e8, 0)
	fundSecond()
	// The split takes the account's only coin, so the fee fails.
	hashes, err := w.PurchaseTickets(acct, 1, v.url, tPass, v.pub)
	if len(hashes) != 1 || err == nil {
		t.Fatalf("%d tickets bought, error %v, want 1 with its fee failed", len(hashes), err)
	}
	n.mineTx(hashes[0].String()) // here the recovery sees only the tip block's tickets
	n.syncedTo(t, w)
	minedIn(t, w, hashes[0].String())
	w.SaveLastUsedVSP(v.url)
	if err := w.UnlockWallet(tPass); err != nil {
		t.Fatal(err)
	}
	defer w.LockWallet()
	_ = w.RecoverUnregisteredVSPTickets() // the fee still has no coin
	buyers, err := w.VSPClient(0, v.url, v.pub)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(buyers.TrackedTickets()); got != 0 {
		t.Errorf("%d fees to be paid from account 0, want none", got)
	}
	fundSecond()
	if err := w.ProcessUnpaidVSPTickets(); err != nil {
		t.Fatal(err)
	}
	feeTx, err := v.paid(t, hashes[0])
	if err != nil {
		t.Fatal(err)
	}
	if spends(feeTx, other) {
		t.Error("the fee was paid from account 0")
	}
}

// TestSimnetPurchaseDuringSend: a purchase that starts while a send has the
// wallet unlocked does not leave it unlocked.
func TestSimnetPurchaseDuringSend(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.StakeEnabledHeight) + 4)
	w := newSkarbWallet(t, n)
	for range 3 {
		n.fund(t, w, 1e8, 0)
	}
	if err := w.NewUnsignedTx(0, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.AddSendDestination(0, n.addr.String(), 1e6, false); err != nil {
		t.Fatal(err)
	}
	// The send saves its transaction before it returns, which waits for the
	// store's one writer.
	batch, err := w.GetWalletDataDb().BeginBatch()
	if err != nil {
		t.Fatal(err)
	}
	endSend := sync.OnceFunc(func() { _ = batch.Rollback() })
	defer endSend()
	sent := make(chan error, 1)
	go func() {
		_, err := w.Broadcast(tPass, "")
		sent <- err
	}()
	waitFor(t, "the send's unlock", 20*time.Second, func() bool { return !w.IsLocked() })
	bought := make(chan error, 1)
	go func() {
		_, err := w.PurchaseTickets(0, 1, "", tPass, nil)
		bought <- err
	}()
	// The purchase needs the store too, and waits for it in the wallet's own
	// PurchaseTickets, which Skarb calls after the unlock.
	waitFor(t, "the purchase's unlock", 20*time.Second, func() bool {
		buf := make([]byte, 1<<20)
		return bytes.Contains(buf[:runtime.Stack(buf, true)], []byte("wallet.(*Wallet).PurchaseTickets("))
	})
	select {
	case err := <-sent:
		t.Fatalf("the send ended before the purchase's unlock: %v", err)
	default:
	}
	endSend()
	if err := <-sent; err != nil {
		t.Errorf("send: %v", err)
	}
	if err := <-bought; err != nil {
		t.Errorf("purchase: %v", err)
	}
	waitFor(t, "wallet locked", 10*time.Second, w.IsLocked)
}

// tVoter is a wallet synced to the node over RPC that votes the tickets it
// buys, so the chain can pass stake validation height. Skarb's own wallets
// sync over SPV with voting off, and cannot.
type tVoter struct {
	w *wallet.Wallet
	s *chain.Syncer
}

func newVoter(t *testing.T, n *tNode) *tVoter {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	db, err := wallet.CreateDB("bdb", filepath.Join(t.TempDir(), "wallet.db"))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := hdkeychain.GenerateSeed(hdkeychain.RecommendedSeedLen)
	if err != nil {
		t.Fatal(err)
	}
	pub := []byte("public")
	if err := wallet.Create(ctx, db, pub, []byte(tPass), seed, tParams); err != nil {
		t.Fatal(err)
	}
	w, err := wallet.Open(ctx, &wallet.Config{DB: db, PubPassphrase: pub, VotingEnabled: true,
		GapLimit: 20, AccountGapLimit: wallet.DefaultAccountGapLimit, RelayFee: txrules.DefaultRelayFeePerKb,
		Params: tParams})
	if err != nil {
		t.Fatal(err)
	}
	// Votes are signed as tickets win, so the wallet stays unlocked.
	if err := w.Unlock(ctx, []byte(tPass), nil); err != nil {
		t.Fatal(err)
	}
	s := chain.NewSyncer(w, &chain.RPCOptions{Address: strings.TrimPrefix(n.rpcURL, "http://"),
		User: "u", Pass: "p", Insecure: true})
	done := make(chan struct{})
	go func() {
		if err := s.Run(ctx); ctx.Err() == nil {
			t.Errorf("voter syncer stopped: %v", err)
		}
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done; db.Close() })
	v := &tVoter{w: w, s: s}
	addr, err := w.NewExternalAddress(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	v.syncedTo(t, n)
	n.mineTx(n.pay(addr.String(), 20e8, 0).TxHash().String())
	return v
}

func (v *tVoter) syncedTo(t *testing.T, n *tNode) {
	t.Helper()
	tip := n.height()
	// Synced turns true after the initial sync, which does not see blocks
	// mined meanwhile, just before the syncer asks for block notifications.
	waitFor(t, fmt.Sprintf("voter synced to %d", tip), 60*time.Second, func() bool {
		synced, h := v.s.Synced(context.Background())
		return synced && h >= tip
	})
}

// mineTo mines to height. From where its tickets can mature in time to vote at
// stake validation height, the voter buys tickets before each block: twice
// the votes a block takes, within the fresh stake a block holds. It mines
// until each split is in a block, as the next purchase spends its change.
func (v *tVoter) mineTo(t *testing.T, n *tNode, height int32) {
	t.Helper()
	start := int32(tParams.StakeValidationHeight) - 2*int32(tParams.TicketMaturity)
	for h := n.height(); h < height; h = n.height() {
		if h < start {
			n.mine(int(start - h))
			continue
		}
		v.syncedTo(t, n)
		nb, err := v.w.NetworkBackend()
		if err != nil {
			t.Fatal(err)
		}
		res, err := v.w.PurchaseTickets(context.Background(), nb,
			&wallet.PurchaseTicketsRequest{Count: 2 * int(tParams.TicketsPerBlock), MinConf: 1})
		if err != nil {
			t.Fatalf("voter tickets at height %d: %v", h, err)
		}
		n.mineTx(res.SplitTx.TxHash().String())
	}
}

// TestSimnetDustVSPFeeSplit: past stake validation height the ticket's split
// carries an output for the VSP fee, and the fee tx spends it, as on mainnet
// and testnet. A fee tx whose change would be dustChange carries no change,
// and the node accepts it.
//
// The VSP quotes against the split's fee output. A first purchase quotes half
// of it, which leaves change, and measures the fee tx's miner fee; the second
// quotes so that the change would be dustChange.
func TestSimnetDustVSPFeeSplit(t *testing.T) {
	n := startNode(t)
	n.mine(int(tParams.CoinbaseMaturity) + 4)
	voter := newVoter(t, n)
	voter.mineTo(t, n, int32(tParams.StakeValidationHeight)+4)
	v := newFakeVSP(t, n)

	// buy buys a VSP ticket from a new wallet with one coin, much larger than
	// the split's fee output, and returns the fee tx and the fee output it
	// spends.
	buy := func() (feeTx *wire.MsgTx, feeOut int64) {
		t.Helper()
		w := newSkarbWallet(t, n)
		n.fund(t, w, 1e8, 0)
		hashes, err := w.PurchaseTickets(0, 1, v.url, tPass, v.pub)
		if err != nil {
			t.Fatalf("VSP purchase: %v", err)
		}
		_, split := n.ticketAndSplit(t, hashes[0])
		feeTx, err = v.paid(t, hashes[0])
		if err != nil {
			t.Fatalf("fee tx %s: the node rejects it: %v", feeTx.TxHash(), err)
		}
		in := feeTx.TxIn[0].PreviousOutPoint
		if len(feeTx.TxIn) != 1 || in.Hash != split.TxHash() {
			t.Fatalf("fee tx %s has %d inputs, want one output of split %s", feeTx.TxHash(),
				len(feeTx.TxIn), split.TxHash())
		}
		return feeTx, split.TxOut[in.Index].Value
	}

	v.setQuote(func(feeOut int64) int64 { return feeOut / 2 })
	cal, calOut := buy()
	if len(cal.TxOut) != 2 {
		t.Fatalf("calibration fee tx %s has %d outputs, want the fee and change", cal.TxHash(), len(cal.TxOut))
	}
	minerFee := calOut - cal.TxOut[0].Value - cal.TxOut[1].Value
	t.Logf("calibration at height %d: fee output %d, miner fee %d", n.height(), calOut, minerFee)

	v.setQuote(func(feeOut int64) int64 { return feeOut - minerFee - dustChange })
	feeTx, feeOut := buy()
	t.Logf("fee output %d, quote %d, would-be change %d", feeOut, feeTx.TxOut[0].Value,
		feeOut-feeTx.TxOut[0].Value-minerFee)
	noDust(t, "VSP fee tx", feeTx)
	if len(feeTx.TxOut) != 1 {
		t.Fatalf("VSP fee tx %s has %d outputs, want the fee only", feeTx.TxHash(), len(feeTx.TxOut))
	}
	n.mineTx(feeTx.TxHash().String())
}
