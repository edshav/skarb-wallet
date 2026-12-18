package trading

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"image"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/device"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/assets"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/notification"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// fakeCoins is libwallet as the page sees it, for one coin.
type fakeCoins struct {
	mu        sync.Mutex
	running   bool
	wallet    *libwallet.CoinWallet
	walletErr error
	txs       []libwallet.CoinTx // newest first
	txReads   []string           // "n after before", per read
	fee       func(atoms uint64) (uint64, bool, error)
	verifyErr error
	sendTxid  string
	sendErr   error
	sendGate  chan struct{} // a send waits on it, when set
	nextErr   error
	feeAsks   []string // "atoms subtract", per estimate
	sends     []string // "address atoms subtract startup", per send
	nextAddrs int
	reads     int // wallet reads
}

func (f *fakeCoins) TradingRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeCoins) TradingCoinWallet(string) (*libwallet.CoinWallet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.wallet, f.walletErr
}

func (f *fakeCoins) TradingCoinTxs(_ string, n int, before string) ([]libwallet.CoinTx, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txReads = append(f.txReads, fmt.Sprintf("%d after %q", n, before))
	start := 0
	if before != "" {
		start = slices.IndexFunc(f.txs, func(tx libwallet.CoinTx) bool { return tx.ID == before }) + 1
	}
	return f.txs[start:min(start+n, len(f.txs))], nil
}

func (f *fakeCoins) TradingCoinNextAddress(string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextAddrs++
	return "", f.nextErr
}

// count reads one of the fake's counters under its lock.
func (f *fakeCoins) count(n *int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *n
}

// sent is the sends made so far.
func (f *fakeCoins) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sends)
}

// waitFor polls cond for up to 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func (f *fakeCoins) TradingCoinSendFee(_, _ string, atoms uint64, subtract bool) (uint64, bool, error) {
	f.mu.Lock()
	f.feeAsks = append(f.feeAsks, fmt.Sprintf("%d %v", atoms, subtract))
	fee := f.fee
	f.mu.Unlock()
	if fee == nil {
		return 1, true, nil
	}
	return fee(atoms)
}

func (f *fakeCoins) TradingCoinSend(_, addr string, atoms uint64, subtract bool, startup string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, fmt.Sprintf("%s %d %v %s", addr, atoms, subtract, startup))
	gate := f.sendGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	return f.sendTxid, f.sendErr
}

func (f *fakeCoins) VerifyStartupPassphrase(string) error { return f.verifyErr }

func testPage(t *testing.T, f *fakeCoins, tab string) *CoinPage {
	t.Helper()
	th := cryptomaterial.NewTheme(assets.FontCollection(), assets.DecredIcons, false)
	l := &load.Load{AppInfo: &load.AppInfo{}, Theme: th, Toast: notification.NewToast(th), Device: &device.Device{}}
	return newCoinPage(l, f, "BTC", tab)
}

// frame runs the page's clicks and form, as a frame does.
func frame(pg *CoinPage) { pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)}) }

// settle waits for the page's send to finish, then runs a frame.
func settle(t *testing.T, pg *CoinPage) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		pg.mu.Lock()
		sending := pg.sending
		pg.mu.Unlock()
		if !sending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("send did not finish")
		}
	}
	frame(pg)
}

// fillSend fills the Send form and clicks Send.
func fillSend(pg *CoinPage, startup string) {
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	pg.startup.Editor.SetText(startup)
	frame(pg)
	pg.send.Click()
	frame(pg)
}

// TestCoinPageMax: Max fills the spendable balance, not the total, and ticks
// "Subtract fee": the fee must come out of all of it.
func TestCoinPageMax(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid", wallet: &libwallet.CoinWallet{Available: 2_500_000, Immature: 3, Locked: 1_000_000, BondLocked: 7}}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()
	pg.max.Click()
	frame(pg)
	if got := pg.amount.Editor.Text(); got != "0.025" {
		t.Errorf("Max: amount %q, want the spendable 0.025", got)
	}
	if !pg.subtract.Value {
		t.Error("Max: subtract fee not ticked")
	}
	pg.address.Editor.SetText("addr")
	pg.startup.Editor.SetText("pass")
	frame(pg)
	pg.send.Click()
	frame(pg)
	settle(t, pg)
	if want := []string{"addr 2500000 true pass"}; !slices.Equal(f.sends, want) {
		t.Errorf("Max, then Send: sends %v, want %v", f.sends, want)
	}
}

// TestCoinPageSend: a wrong startup password stops the send and shows under
// its field; a send core refuses as too small shows under the amount and keeps
// the form; a send that goes out clears the form. The startup password is
// cleared after each send, on a tab switch and when the page is left.
func TestCoinPageSend(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, verifyErr: errors.New(utils.ErrInvalidPassphrase)}
	pg := testPage(t, f, values.StrSend)
	pg.refresh()

	fillSend(pg, "wrong")
	settle(t, pg)
	if len(f.sends) != 0 {
		t.Errorf("wrong startup password: sent %v", f.sends)
	}
	if !pg.startup.HasError() {
		t.Error("wrong startup password: no error under its field")
	}
	if got := pg.startup.Editor.Text(); got != "" {
		t.Errorf("wrong startup password: field kept %q", got)
	}
	pg.startup.Editor.SetText("p")
	frame(pg)
	if pg.startup.HasError() {
		t.Error("startup password edited: its error kept")
	}

	f.verifyErr, f.sendErr = nil, libwallet.ErrTradingAmountTooSmall
	fillSend(pg, "pass")
	settle(t, pg)
	if !pg.amount.HasError() {
		t.Error("too small: no error under the amount")
	}
	if pg.address.Editor.Text() != "addr" || pg.amount.Editor.Text() != "0.01" {
		t.Errorf("too small: form %q %q, want it kept", pg.address.Editor.Text(), pg.amount.Editor.Text())
	}
	if got := pg.startup.Editor.Text(); got != "" {
		t.Errorf("too small: startup field kept %q", got)
	}

	f.sendErr, f.sendTxid = nil, "txid"
	fillSend(pg, "pass")
	settle(t, pg)
	if want := []string{"addr 1000000 false pass", "addr 1000000 false pass"}; !slices.Equal(f.sends, want) {
		t.Errorf("sends %v, want %v", f.sends, want)
	}
	if a, m, s := pg.address.Editor.Text(), pg.amount.Editor.Text(), pg.startup.Editor.Text(); a != "" || m != "" || s != "" {
		t.Errorf("after the send: form %q %q %q, want it cleared", a, m, s)
	}

	pg.startup.Editor.SetText("pass")
	pg.SelectTab(values.StrInfo)
	if got := pg.startup.Editor.Text(); got != "" {
		t.Errorf("tab switch: startup field kept %q", got)
	}
	pg.SelectTab(values.StrSend)
	pg.startup.Editor.SetText("pass")
	frame(pg)
	if pg.lastStartup != "pass" {
		t.Fatalf("the form read %q", pg.lastStartup)
	}
	pg.OnNavigatedFrom()
	if got := pg.startup.Editor.Text() + pg.lastStartup; got != "" {
		t.Errorf("page left: startup password kept %q", got)
	}
}

// TestCoinPageFeeStale: an estimate for an earlier form does not replace the
// later one's.
func TestCoinPageFeeStale(t *testing.T) {
	release := make(chan struct{})
	f := &fakeCoins{running: true, fee: func(atoms uint64) (uint64, bool, error) {
		if atoms == 100 {
			<-release
			return 7, true, nil
		}
		return 9, true, nil
	}}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.000001")
	frame(pg)
	pg.amount.Editor.SetText("0.000002")
	frame(pg)
	fee := func() string {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return pg.fee
	}
	for deadline := time.Now().Add(5 * time.Second); fee() != "0.00000009 BTC"; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("fee %q, want the later form's", fee())
		}
	}
	close(release)
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if got := fee(); got != "0.00000009 BTC" {
			t.Fatalf("fee %q after the earlier estimate, want the later form's", got)
		}
	}
}

// TestCoinPageReads: Transactions reads one more than a page to tell whether
// a next page exists, pages back and forth, and opens on its first page; a
// read that finds trading stopped says so; Info's rows and the list's labels.
func TestCoinPageReads(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}
	for i := range txsPerPage + 1 {
		f.txs = append(f.txs, libwallet.CoinTx{ID: fmt.Sprint(i)})
	}
	pg := testPage(t, f, values.StrTransactions)
	pg.refresh()
	if !pg.state.more || len(pg.state.txs) != txsPerPage || f.txReads[0] != fmt.Sprintf("%d after \"\"", txsPerPage+1) {
		t.Errorf("first page of %d: more %v, %d shown, read %v", len(f.txs), pg.state.more, len(pg.state.txs), f.txReads)
	}
	pg.prevPage.Click()
	frame(pg)
	if len(pg.pages) != 1 {
		t.Fatalf("back from the first page: pages %q", pg.pages)
	}
	pg.nextPage.Click()
	frame(pg)
	pg.nextPage.Click() // before the next page is read: waits for it
	frame(pg)
	if want := []string{"", fmt.Sprint(txsPerPage - 1)}; !slices.Equal(pg.pages, want) {
		t.Errorf("two clicks before a read: pages %q, want %q", pg.pages, want)
	}
	pg.refresh()
	if want := []string{"", fmt.Sprint(txsPerPage - 1)}; !slices.Equal(pg.pages, want) || pg.state.more || len(pg.state.txs) != 1 {
		t.Errorf("next page: pages %q, more %v, %d shown; want %q, no more, 1", pg.pages, pg.state.more, len(pg.state.txs), want)
	}
	pg.prevPage.Click()
	frame(pg)
	if !slices.Equal(pg.pages, []string{""}) {
		t.Errorf("back from the second page: pages %q, want the first", pg.pages)
	}
	pg.refresh()
	pg.nextPage.Click()
	frame(pg)
	pg.SelectTab(values.StrTransactions)
	if !slices.Equal(pg.pages, []string{""}) {
		t.Errorf("tab opened again: pages %q, want the first", pg.pages)
	}

	f.txs = f.txs[:txsPerPage]
	pg.refresh()
	if pg.state.more {
		t.Errorf("exactly a page: more")
	}

	f.walletErr = errors.New("wallet read failed")
	pg.refresh()
	if !pg.state.running || pg.state.err == nil {
		t.Errorf("a read failing: running %v, error %v; want running, the error", pg.state.running, pg.state.err)
	}
	f.walletErr = libwallet.ErrTradingNotRunning
	pg.refresh()
	if pg.state.running {
		t.Error("trading stopped: page still running")
	}

	info := testPage(t, f, values.StrInfo)
	info.viewAll.Click()
	frame(info)
	if got := info.SelectedTab(); got != values.StrTransactions {
		t.Errorf("View All: tab %q, want Transactions", got)
	}

	w := &libwallet.CoinWallet{Available: 1, Immature: 2, OrderLocked: 3, ContractLocked: 4, BondLocked: 5, BondReserves: 6, Locked: 9}
	want := []balanceRow{{values.StrTotalBalance, w.Total()}, {values.StrLabelSpendable, 1}, {values.StrImmature, 2}, {values.StrLockedInOrders, 3},
		{values.StrInSwapContracts, 4}, {values.StrInBonds, 5}, {values.StrReservedForBondRenewal, 6}}
	if got := balanceRows(w); !slices.Equal(got, want) {
		t.Errorf("Info rows %v, want %v", got, want)
	}
	if txKind(libwallet.CoinTx{Received: true}) != values.String(values.StrReceived) || txKind(libwallet.CoinTx{}) != values.String(values.StrSent) {
		t.Error("Received and Sent labels swapped")
	}
}

// TestCoinPageReceive: Copy copies the address the page shows, Next address
// asks the wallet for a new one.
func TestCoinPageReceive(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Address: "bcrt1qshown"}}
	pg := testPage(t, f, values.StrReceive)
	pg.refresh()
	router := new(input.Router)
	pg.copyAddr.Click()
	pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops), Source: router.Source()})
	if _, got, ok := router.WriteClipboard(); !ok || string(got) != "bcrt1qshown" {
		t.Errorf("Copy: clipboard %q, %v; want the shown address", got, ok)
	}
	if msg, ok := pg.Toast.Message(); msg != values.String(values.StrCopied) || !ok {
		t.Errorf("Copy: message %q, %v; want %q", msg, ok, values.String(values.StrCopied))
	}

	// With no address shown yet, Copy copies nothing and says nothing.
	empty := testPage(t, &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}, values.StrReceive)
	empty.refresh()
	router = new(input.Router)
	empty.copyAddr.Click()
	empty.HandleUserInteractions(layout.Context{Ops: new(op.Ops), Source: router.Source()})
	if _, got, ok := router.WriteClipboard(); ok {
		t.Errorf("Copy with no address: clipboard %q", got)
	}
	if msg, _ := empty.Toast.Message(); msg != "" {
		t.Errorf("Copy with no address: message %q", msg)
	}
	pg.nextAddr.Click()
	frame(pg)
	waitFor(t, "Next address: no new address asked for", func() bool { return f.count(&f.nextAddrs) > 0 })
	time.Sleep(50 * time.Millisecond)
	if got := f.count(&f.nextAddrs); got != 1 {
		t.Errorf("Next address: %d new addresses asked for, want 1", got)
	}
}

// TestCoinPageReadLoop: the page reads core while it shows and stops when
// left.
func TestCoinPageReadLoop(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}
	pg := testPage(t, f, values.StrInfo)
	pg.OnNavigatedTo()
	waitFor(t, "shown: no read", func() bool { return f.count(&f.reads) > 0 })
	pg.OnNavigatedFrom()
	if pg.cancel != nil {
		t.Fatal("left: read loop kept")
	}
	// A read under way when left ends: wait for the count to settle.
	n := f.count(&f.reads)
	for settled := 0; settled < 3; time.Sleep(20 * time.Millisecond) {
		if m := f.count(&f.reads); m == n {
			settled++
		} else {
			n, settled = m, 0
		}
	}
	pg.refreshSoon()
	time.Sleep(100 * time.Millisecond)
	if got := f.count(&f.reads); got != n {
		t.Errorf("left: %d reads after, want none", got-n)
	}
	pg.OnNavigatedTo()
	waitFor(t, "shown again: no read", func() bool { return f.count(&f.reads) > n })
	pg.OnNavigatedFrom()

	// Each frame starts the loop: only the first does.
	var runs atomic.Int32
	l := newReadLoop()
	l.start(func() { runs.Add(1) })
	l.start(func() { runs.Add(1) })
	waitFor(t, "started: no read", func() bool { return runs.Load() > 0 })
	time.Sleep(100 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Errorf("started twice: %d loops", got)
	}
	l.stop()
	// Home passes a page shown over it on to this one's OnNavigatedFrom, not
	// its return: drawing the page starts the reads again.
	n = f.count(&f.reads)
	gtx := layout.Context{Ops: new(op.Ops), Constraints: layout.Exact(image.Pt(800, 600))}
	pg.Layout(gtx)
	waitFor(t, "drawn again: no read", func() bool { return f.count(&f.reads) > n })
	pg.OnNavigatedFrom()
}

// TestCoinPageErrors: an address the wallet does not take shows under the
// address field, from the estimate or the send; any other send error shows
// as the form's error line.
func TestCoinPageErrors(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, fee: func(uint64) (uint64, bool, error) { return 0, false, nil }}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("not an address")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	waitFor(t, "estimate: no error under the address", func() bool { frame(pg); return pg.address.HasError() })
	pg.amount.SetError("x")
	pg.address.Editor.SetText("another")
	frame(pg)
	if pg.address.HasError() || pg.amount.HasError() {
		t.Error("form changed: field errors kept")
	}
	// An estimate that failed right before the form changes is of the old form.
	pg.mu.Lock()
	pg.amountErr, pg.addrErr = "old", "old"
	pg.mu.Unlock()
	pg.address.Editor.SetText("a third")
	frame(pg)
	if pg.amount.HasError() || pg.address.HasError() {
		t.Error("form changed: the old form's errors show")
	}

	f.mu.Lock()
	f.fee = func(uint64) (uint64, bool, error) { return 0, false, libwallet.ErrTradingInsufficientFunds }
	f.mu.Unlock()
	pg.amount.Editor.SetText("2")
	frame(pg)
	waitFor(t, "estimate short of funds: no error under the amount", func() bool { frame(pg); return pg.amount.HasError() })

	f.mu.Lock()
	f.fee = nil
	f.mu.Unlock()
	for _, c := range []struct {
		name               string
		err                error
		addr, amount, line bool
	}{
		{"send of a bad address", errors.New(utils.ErrInvalidAddress), true, false, false},
		{"send short of funds", libwallet.ErrTradingInsufficientFunds, false, true, false},
		{"send failing", errors.New("insufficient funds"), false, false, true},
	} {
		f.mu.Lock()
		f.sendErr = c.err
		f.mu.Unlock()
		pg.address.SetError("")
		pg.amount.SetError("")
		fillSend(pg, "pass")
		settle(t, pg)
		pg.mu.Lock()
		line := pg.sendErr != ""
		pg.mu.Unlock()
		if pg.address.HasError() != c.addr || pg.amount.HasError() != c.amount || line != c.line {
			t.Errorf("%s: under the address %v, under the amount %v, error line %v; want %v, %v, %v", c.name, pg.address.HasError(), pg.amount.HasError(), line, c.addr, c.amount, c.line)
		}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{libwallet.ErrTradingAmountTooSmall, values.String(values.StrInvalidAmount)},
		{libwallet.ErrTradingInsufficientFunds, values.String(values.StrInsufficientFund)},
	} {
		pg.mu.Lock()
		pg.amountErr = ""
		pg.setFieldErr(c.err)
		got := pg.amountErr
		pg.mu.Unlock()
		if got != c.want {
			t.Errorf("%v: under the amount %q, want %q", c.err, got, c.want)
		}
	}
}

// TestCoinPageRows: a transaction row shows its kind, its amount, and its date
// or Pending; the pager's arrows show back past the first page and forward
// while a next page exists.
func TestCoinPageRows(t *testing.T) {
	at := time.Date(2026, 12, 14, 10, 30, 0, 0, time.Local)
	for _, c := range []struct {
		tx                 libwallet.CoinTx
		kind, amount, when string
	}{
		{libwallet.CoinTx{Received: true, Atoms: 2_500_000, Time: at}, values.String(values.StrReceived), "0.025 BTC", "2026-12-14 10:30"},
		{libwallet.CoinTx{Atoms: 1}, values.String(values.StrSent), "0.00000001 BTC", values.String(values.StrPending)},
	} {
		if kind, amount, when := txRow(c.tx, "BTC"); kind != c.kind || amount != c.amount || when != c.when {
			t.Errorf("row %+v: %q %q %q, want %q %q %q", c.tx, kind, amount, when, c.kind, c.amount, c.when)
		}
	}
	for _, c := range []struct {
		page             int
		more, prev, next bool
	}{{1, false, false, false}, {1, true, false, true}, {2, false, true, false}, {3, true, true, true}} {
		if prev, next := pagerArrows(c.page, c.more); prev != c.prev || next != c.next {
			t.Errorf("page %d, more %v: arrows %v %v, want %v %v", c.page, c.more, prev, next, c.prev, c.next)
		}
	}
}

// TestCoinPageSendGuards: the Send click refuses an amount that does not
// parse and an empty address before asking anything; while a send runs, Send
// is disabled and a second click sends nothing; a send that goes out says so.
func TestCoinPageSendGuards(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, sendTxid: "txid"}
	pg := testPage(t, f, values.StrSend)
	for _, c := range []struct {
		name, addr, amount string
		field              *cryptomaterial.Editor
	}{{"bad amount", "addr", "1e3", &pg.amount}, {"no address", "", "0.01", &pg.address}} {
		pg.address.Editor.SetText(c.addr)
		pg.amount.Editor.SetText(c.amount)
		pg.address.SetError("")
		pg.amount.SetError("")
		frame(pg)
		pg.send.Click()
		frame(pg)
		pg.mu.Lock()
		sending := pg.sending
		pg.mu.Unlock()
		if sent := f.sent(); sending || len(sent) != 0 {
			t.Errorf("%s: sending %v, sends %v; want refused", c.name, sending, sent)
		}
		if !c.field.HasError() {
			t.Errorf("%s: no error under its field", c.name)
		}
	}

	gate := make(chan struct{})
	f.sendGate = gate
	fillSend(pg, "pass")
	waitFor(t, "send not started", func() bool { return len(f.sent()) > 0 })
	frame(pg)
	if pg.send.Enabled() {
		t.Error("send running: Send enabled")
	}
	pg.startup.Editor.SetText("pass")
	pg.send.Click() // a disabled button still takes the click: the send guard drops it
	frame(pg)
	close(gate)
	settle(t, pg)
	if got := f.sent(); len(got) != 1 {
		t.Errorf("a second click while sending: sends %v, want one", got)
	}
	// The message follows the send's end.
	waitFor(t, "sent: no message", func() bool {
		msg, ok := pg.Toast.Message()
		return msg == values.String(values.StrTxSent) && ok
	})
}

// TestCoinPageLines: Info's wallet status, the error lines' wording, and Next
// address's error toast.
func TestCoinPageLines(t *testing.T) {
	if got := syncLine(&libwallet.CoinWallet{Synced: true}); got != values.String(values.StrSynced) {
		t.Errorf("synced: %q", got)
	}
	want := values.String(values.StrBlockHeaderFetched) + " " + values.StringF(values.StrBlockHeaderFetchedCount, 90, 100)
	if got := syncLine(&libwallet.CoinWallet{Blocks: 90, TargetHeight: 100}); got != want {
		t.Errorf("syncing: %q, want %q", got, want)
	}
	err := errors.New(utils.ErrInvalidPassphrase)
	if got := errLine(err); got != values.String(values.StrInvalidPassphrase) {
		t.Errorf("error line %q, want the translated %q", got, values.String(values.StrInvalidPassphrase))
	}
	if got := errLine(libwallet.ErrTradingInsufficientFunds); got != values.String(values.StrInsufficientFund) {
		t.Errorf("funds short: error line %q, want %q", got, values.String(values.StrInsufficientFund))
	}
	f := &fakeCoins{running: true, nextErr: err}
	pg := testPage(t, f, values.StrReceive)
	pg.nextAddr.Click()
	frame(pg)
	waitFor(t, "Next address failing: no error toast", func() bool {
		msg, ok := pg.Toast.Message()
		return msg == values.String(values.StrInvalidPassphrase) && !ok
	})
}

// TestCoinPageInfoReads: Info reads the five newest transactions.
func TestCoinPageInfoReads(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{}}
	for i := range 7 {
		f.txs = append(f.txs, libwallet.CoinTx{ID: fmt.Sprint(i)})
	}
	pg := testPage(t, f, values.StrInfo)
	pg.refresh()
	if want := []string{fmt.Sprintf("%d after \"\"", recentTxs)}; !slices.Equal(f.txReads, want) || len(pg.state.txs) != recentTxs {
		t.Errorf("Info: reads %v, %d shown; want %v, %d", f.txReads, len(pg.state.txs), want, recentTxs)
	}
}

// settledReads waits up to 5 s for the page's wallet reads to stop, and
// returns their count.
func settledReads(t *testing.T, f *fakeCoins) int {
	t.Helper()
	n := f.count(&f.reads)
	deadline := time.Now().Add(5 * time.Second)
	for settled := 0; settled < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("reads never settle")
		}
		if m := f.count(&f.reads); m == n {
			settled++
		} else {
			n, settled = m, 0
		}
	}
	return n
}

// TestCoinPageWakes: a shown page reads again at once after a tab switch, a
// page click, a send and Next address, and every tick on its own.
func TestCoinPageWakes(t *testing.T) {
	f := &fakeCoins{running: true, sendTxid: "txid", wallet: &libwallet.CoinWallet{Available: 1e8}}
	for i := range txsPerPage + 1 {
		f.txs = append(f.txs, libwallet.CoinTx{ID: fmt.Sprint(i)})
	}
	pg := testPage(t, f, values.StrTransactions)
	pg.tick = time.Hour
	pg.OnNavigatedTo()
	defer pg.OnNavigatedFrom()
	for _, c := range []struct {
		name string
		do   func()
	}{
		{"tab switch", func() { pg.SelectTab(values.StrTransactions) }},
		{"page click", func() { pg.nextPage.Click(); frame(pg) }},
		{"send", func() { fillSend(pg, "pass"); settle(t, pg) }},
		{"Next address", func() { pg.nextAddr.Click(); frame(pg) }},
	} {
		n := settledReads(t, f)
		c.do()
		waitFor(t, c.name+": no read after it", func() bool { return f.count(&f.reads) > n })
	}
	pg.OnNavigatedFrom()

	settledReads(t, f)
	pg.tick = 10 * time.Millisecond
	pg.OnNavigatedTo()
	start := f.count(&f.reads)
	waitFor(t, "tick: no reads on their own", func() bool { return f.count(&f.reads) >= start+3 })
}

// TestCoinPageFeeForm: the estimate follows "Subtract fee" alone, and the fee
// line clears while the amount does not parse or the address is empty.
func TestCoinPageFeeForm(t *testing.T) {
	f := &fakeCoins{running: true, fee: func(uint64) (uint64, bool, error) { return 5, true, nil }}
	pg := testPage(t, f, values.StrSend)
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	asks := func(want ...string) func() bool {
		return func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Equal(f.feeAsks, want)
		}
	}
	waitFor(t, "no estimate", asks("1000000 false")) // each estimate runs off the frame
	pg.subtract.Value = true
	frame(pg)
	waitFor(t, "subtract: not estimated again", asks("1000000 false", "1000000 true"))
	fee := func() string {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return pg.fee
	}
	waitFor(t, "no fee shown", func() bool { return fee() != "" })
	for _, c := range []struct{ name, addr, amount string }{{"bad amount", "addr", "abc"}, {"no address", "", "0.01"}} {
		pg.address.Editor.SetText("addr")
		pg.amount.Editor.SetText("0.02")
		frame(pg)
		waitFor(t, c.name+": no fee before", func() bool { return fee() != "" })
		pg.address.Editor.SetText(c.addr)
		pg.amount.Editor.SetText(c.amount)
		frame(pg)
		if got := fee(); got != "" {
			t.Errorf("%s: fee line %q kept", c.name, got)
		}
	}
}

// TestCoinPageStartupCheckErr: a startup password check failing for another
// reason shows on the form's error line, not under the field, and sends
// nothing.
func TestCoinPageStartupCheckErr(t *testing.T) {
	failed := errors.New("config read failed")
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}, verifyErr: failed}
	pg := testPage(t, f, values.StrSend)
	fillSend(pg, "pass")
	settle(t, pg)
	pg.mu.Lock()
	line := pg.sendErr
	pg.mu.Unlock()
	if line != errLine(failed) || pg.startup.HasError() || len(f.sent()) != 0 {
		t.Errorf("check failing: line %q, under the field %v, sends %v; want %q, false, none", line, pg.startup.HasError(), f.sent(), errLine(failed))
	}
}

// TestCoinPageNewAddress: Receive follows the wallet's address as it changes.
func TestCoinPageNewAddress(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Address: "bcrt1qfirst"}}
	pg := testPage(t, f, values.StrReceive)
	pg.refresh()
	f.mu.Lock()
	f.wallet = &libwallet.CoinWallet{Address: "bcrt1qsecond"}
	f.mu.Unlock()
	pg.refresh()
	if got := pg.qrAddress(); got != "bcrt1qsecond" {
		t.Errorf("new address: Receive shows %q, want bcrt1qsecond", got)
	}
}

// TestCoinPageStoppedReads: with trading not running, a refresh asks core
// for nothing.
func TestCoinPageStoppedReads(t *testing.T) {
	f := &fakeCoins{wallet: &libwallet.CoinWallet{}}
	pg := testPage(t, f, values.StrInfo)
	pg.refresh()
	if n := f.count(&f.reads); n != 0 || len(f.txReads) != 0 {
		t.Errorf("stopped: %d wallet reads, transaction reads %v; want none", n, f.txReads)
	}
}

// TestCoinPageFirstState: before its first read, the page shows trading as
// the backend reports it.
func TestCoinPageFirstState(t *testing.T) {
	for _, running := range []bool{true, false} {
		if pg := testPage(t, &fakeCoins{running: running}, values.StrInfo); pg.state.running != running {
			t.Errorf("trading running %v: the page starts with %v", running, pg.state.running)
		}
	}
}

// fakeWindow counts the page's redraws; nothing else of it is used.
type fakeWindow struct {
	app.WindowNavigator
	mu      sync.Mutex
	reloads int
}

func (w *fakeWindow) Reload() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reloads++
}

func (w *fakeWindow) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reloads
}

// TestCoinPageRedraws: the shown page redraws when a read lands and when a
// fee estimate lands.
func TestCoinPageRedraws(t *testing.T) {
	f := &fakeCoins{running: true, wallet: &libwallet.CoinWallet{Available: 1e8}}
	pg := testPage(t, f, values.StrSend)
	win := new(fakeWindow)
	pg.OnAttachedToNavigator(win)
	pg.refresh()
	if win.count() != 1 {
		t.Errorf("read: %d redraws, want 1", win.count())
	}
	pg.address.Editor.SetText("addr")
	pg.amount.Editor.SetText("0.01")
	frame(pg)
	waitFor(t, "fee estimate: no redraw", func() bool { return win.count() == 2 })
}
