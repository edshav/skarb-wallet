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
}

func newFakeVSP(t *testing.T, n *tNode) *fakeVSP {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	v := &fakeVSP{t: t, n: n, pub: pub, priv: priv,
		feeTx: map[string]*wire.MsgTx{}, feeErr: map[string]error{}}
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
		tx := decodeTx(t, req.FeeTx)
		_, err := n.call("sendrawtransaction", req.FeeTx)
		if err != nil {
			// A retry may post the same fee tx again; the node holding it is
			// what counts.
			if _, held := n.rawTx(tx.TxHash().String()); held == nil {
				err = nil
			}
		}
		v.mu.Lock()
		v.feeTx[req.TicketHash] = tx
		v.feeErr[req.TicketHash] = err
		v.mu.Unlock()
		v.reply(w, vspd.PayFeeResponse{Timestamp: time.Now().Unix(), Request: body})
	})
	mux.HandleFunc("/api/v3/ticketstatus", func(w http.ResponseWriter, r *http.Request) {
		body := v.body(r)
		var req vspd.TicketStatusRequest
		_ = json.Unmarshal(body, &req)
		v.mu.Lock()
		tx := v.feeTx[req.TicketHash]
		v.mu.Unlock()
		resp := vspd.TicketStatusResponse{Timestamp: time.Now().Unix(), FeeTxStatus: "none", Request: body}
		if tx != nil {
			resp.FeeTxStatus, resp.FeeTxHash = "broadcast", tx.TxHash().String()
		}
		v.reply(w, resp)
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
