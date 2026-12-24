package dcr

import (
	"context"
	"fmt"
	"maps"
	"math/big"
	"runtime/trace"
	"slices"
	"strings"
	"sync"
	"time"

	vspd "github.com/decred/vspd/types/v3"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-wallet/errors"
	w "github.com/monetarium/monetarium-wallet/wallet"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

func (asset *Asset) TotalStakingRewards() (int64, error) {
	voteTransactions, err := asset.GetTransactionsRaw(0, 0, TxFilterVoted, true, "")
	if err != nil {
		return 0, err
	}

	var totalRewards int64
	for _, tx := range voteTransactions {
		totalRewards += tx.VoteReward
	}

	return totalRewards, nil
}

// TotalStakingRewardsByCoin sums this wallet's staking earnings per coin.
// VAR — the vote subsidies (VoteReward over voted tickets, the same value
// TotalStakingRewards returns). Each SKA coin — the PoS-side stake-fee
// (SF SSFee) reward transactions, whose Amount is the wallet-owned minted
// reward (outputs − inputs; see decodetx.go). Totals are big.Int because a
// single SKA amount at 1e18 atoms/coin can overflow int64. Coins with no
// earnings are simply absent from the map — the caller decides how to render
// a zero row.
func (asset *Asset) TotalStakingRewardsByCoin() (map[cointype.CoinType]*big.Int, error) {
	totals := make(map[cointype.CoinType]*big.Int)

	voteTxs, err := asset.GetTransactionsRaw(0, 0, TxFilterVoted, true, "")
	if err != nil {
		return nil, err
	}
	varTotal := new(big.Int)
	for _, tx := range voteTxs {
		varTotal.Add(varTotal, big.NewInt(tx.VoteReward))
	}
	totals[cointype.CoinTypeVAR] = varTotal

	// TxFilterRewardPoS also matches votes and revocations (VAR side, already
	// counted above via VoteReward) — keep only the SSFee distributions.
	rewardTxs, err := asset.GetTransactionsRaw(0, 0, TxFilterRewardPoS, true, "")
	if err != nil {
		return nil, err
	}
	for _, tx := range rewardTxs {
		if !tx.IsStakeFee {
			continue
		}
		ct := cointype.CoinType(tx.CoinType)
		amt := big.NewInt(tx.Amount)
		if tx.AmountAtoms != "" {
			if parsed, ok := new(big.Int).SetString(tx.AmountAtoms, 10); ok {
				amt = parsed
			}
		}
		if cur := totals[ct]; cur != nil {
			cur.Add(cur, amt)
		} else {
			totals[ct] = amt
		}
	}
	return totals, nil
}

func (asset *Asset) TicketMaturity() int32 {
	return int32(asset.chainParams.TicketMaturity)
}

func (asset *Asset) TicketExpiry() int32 {
	return int32(asset.chainParams.TicketExpiry)
}

func (asset *Asset) StakingOverview() (stOverview *StakingOverview, err error) {
	stOverview = &StakingOverview{}

	stOverview.Voted, err = asset.CountTransactions(TxFilterVoted)
	if err != nil {
		return nil, err
	}

	stOverview.Revoked, err = asset.CountTransactions(TxFilterRevoked)
	if err != nil {
		return nil, err
	}

	stOverview.Live, err = asset.CountTransactions(TxFilterLive)
	if err != nil {
		return nil, err
	}

	stOverview.Immature, err = asset.CountTransactions(TxFilterImmature)
	if err != nil {
		return nil, err
	}

	stOverview.Expired, err = asset.CountTransactions(TxFilterExpired)
	if err != nil {
		return nil, err
	}

	stOverview.Unmined, err = asset.CountTransactions(TxFilterUnmined)
	if err != nil {
		return nil, err
	}

	stOverview.All = stOverview.Unmined + stOverview.Immature + stOverview.Live + stOverview.Voted +
		stOverview.Revoked + stOverview.Expired

	return stOverview, nil
}

// TicketPrice returns the price of a ticket for the next block, also known as
// the stake difficulty. May be incorrect if blockchain sync is ongoing or if
// blockchain is not up-to-date.
func (asset *Asset) TicketPrice() (*TicketPriceResponse, error) {
	if !asset.WalletOpened() {
		return nil, utils.ErrDCRNotInitialized
	}

	ctx, _ := asset.ShutdownContextWithCancel()
	sdiff, err := asset.Internal().DCR.NextStakeDifficulty(ctx)
	if err != nil {
		return nil, err
	}

	_, tipHeight := asset.Internal().DCR.MainChainTip(ctx)
	resp := &TicketPriceResponse{
		TicketPrice: int64(sdiff),
		Height:      tipHeight,
	}
	return resp, nil
}

// A failed VSP fee of a ticket buyer's ticket is asked about this often, and
// keeps the wallet unlocked at most this long.
const (
	vspFeeCheckInterval = time.Minute
	vspFeeHoldLimit     = 24 * time.Hour
)

// holdUnlock counts work that needs the wallet unlocked (a send, a ticket
// purchase, a ticket buyer run, its VSP fee not paid yet) until release is
// called. The last release locks the wallet if unlockHeld had unlocked it, so
// work that ends does not lock the wallet under other work.
func (asset *Asset) holdUnlock() (release func()) {
	asset.unlockHoldMu.Lock()
	defer asset.unlockHoldMu.Unlock()
	asset.unlockHolds++
	return func() {
		asset.unlockHoldMu.Lock()
		defer asset.unlockHoldMu.Unlock()
		asset.unlockHolds--
		if asset.unlockHolds == 0 && asset.heldUnlock {
			asset.heldUnlock = false
			asset.Wallet.LockWallet()
		}
	}
}

// unlockHeld unlocks the wallet for the caller's holdUnlock hold, or checks the
// passphrase if it is unlocked already.
func (asset *Asset) unlockHeld(passphrase string) error {
	return asset.unlockHeldWith(asset.UnlockWallet, strings.TrimSpace(passphrase))
}

// unlockHeldWith is unlockHeld with the unlock function to use.
func (asset *Asset) unlockHeldWith(unlock func(string) error, passphrase string) error {
	asset.unlockHoldMu.Lock()
	defer asset.unlockHoldMu.Unlock()
	wasLocked := asset.IsLocked()
	if !wasLocked && asset.HasWalletSeed() {
		// With a wrong passphrase unlock would lock the wallet under the work
		// that holds it; the seed check does not.
		return asset.CheckPassphrase(passphrase)
	}
	if err := unlock(passphrase); err != nil {
		return err
	}
	asset.heldUnlock = asset.heldUnlock || wasLocked
	return nil
}

// LockWallet locks the wallet at once, whatever holds it unlocked. Who unlocks
// it next decides whether the holds left lock it.
func (asset *Asset) LockWallet() {
	asset.unlockHoldMu.Lock()
	defer asset.unlockHoldMu.Unlock()
	asset.heldUnlock = false
	asset.Wallet.LockWallet()
}

// holdUnlockWhile holds the wallet unlocked while needed reports true, asked
// at once and then at every interval, for at most limit. It does not wait, and
// ends early if it finds the wallet locked or closed.
func (asset *Asset) holdUnlockWhile(needed func(context.Context) bool, every, limit time.Duration) {
	release := asset.holdUnlock()
	ctx, cancel := asset.ShutdownContextWithCancel()
	// Round drops the monotonic clock, which stops while the computer sleeps.
	end := time.Now().Add(limit).Round(0)
	go func() {
		defer release()
		defer cancel()
		ctx, cancel := context.WithDeadline(ctx, end) // for a needed that takes long
		defer cancel()
		waiting := false
		for ctx.Err() == nil && asset.WalletOpened() && !asset.IsLocked() && time.Now().Before(end) && needed(ctx) {
			if !waiting {
				waiting = true
				log.Infof("[%d] A VSP fee is unpaid: the wallet stays unlocked for at most %v", asset.ID, limit)
			}
			select {
			case <-ctx.Done():
			case <-time.After(every):
			}
		}
		if waiting {
			log.Infof("[%d] No longer keeping the wallet unlocked for VSP fees", asset.ID)
		}
	}()
}

// holdForVSPFees keeps the wallet unlocked while the VSP fee of one of the
// tickets a ticket buyer run bought is unpaid: the wallet's fee jobs retry it,
// and can sign only while it is unlocked. No other ticket's fee counts.
func (asset *Asset) holdForVSPFees(bought []chainhash.Hash) {
	asset.holdUnlockWhile(func(ctx context.Context) bool {
		return asset.vspFeeUnpaid(ctx, bought)
	}, vspFeeCheckInterval, vspFeeHoldLimit)
}

// vspFeeUnpaid reports whether one of the tickets that the wallet still pays a
// VSP fee for has a fee its VSP does not have, or its VSP does not answer.
func (asset *Asset) vspFeeUnpaid(ctx context.Context, tickets []chainhash.Hash) bool {
	asset.vspMu.RLock()
	clients := slices.Collect(maps.Values(asset.vspClients))
	asset.vspMu.RUnlock()
	for _, client := range clients {
		for _, ticket := range client.TrackedTickets() {
			if !slices.Contains(tickets, ticket.TicketHash) {
				continue
			}
			status, err := client.TicketStatus(ctx,
				vspd.TicketStatusRequest{TicketHash: ticket.TicketHash.String()}, ticket.CommitmentAddr)
			if err != nil {
				log.Debugf("[%d] VSP fee status of ticket %v: %v", asset.ID, ticket.TicketHash, err)
				return true
			}
			if !vspHasFee(status.FeeTxStatus, status.FeeTxHash, ticket.FeeHash) {
				return true
			}
		}
	}
	return false
}

// vspHasFee reports whether a VSP that answers with status and vspHash has the
// fee tx feeHash of the wallet's fee job. After "error" the job still has its
// tx if the VSP took it, and nothing waits for that one. A refused fee leaves
// no tx.
func vspHasFee(status, vspHash string, feeHash chainhash.Hash) bool {
	switch status {
	case "received", "broadcast", "confirmed":
		return true
	case "error":
		return vspHash == feeHash.String()
	}
	return false
}

// PurchaseTickets purchases tickets from the asset.
// Returns a slice of hashes for tickets purchased.
//
// An empty vspHost requests a direct (solo) purchase: no VSP client is
// created and request.VSPClient stays nil, which
// wallet.purchaseTickets natively treats as "no fee reservation, no fee
// processing" while still deriving voting rights from VotingAccount. The
// ticket must then be voted by a voting-enabled wallet holding this seed —
// this SPV app itself does not vote.
func (asset *Asset) PurchaseTickets(account, numTickets int32, vspHost, passphrase string, vspPubKey []byte) ([]*chainhash.Hash, error) {
	if !asset.WalletOpened() {
		return nil, utils.ErrDCRNotInitialized
	}
	if err := asset.checkTickets(uint32(account)); err != nil {
		return nil, err
	}

	var vspClient *w.VSPClient
	if vspHost != "" {
		if len(vspPubKey) == 0 {
			return nil, fmt.Errorf("cannot buy a VSP ticket without VSP public key")
		}
		var err error
		vspClient, err = asset.VSPClient(account, vspHost, vspPubKey)
		if err != nil {
			return nil, fmt.Errorf("VSP Server instance failed to start: %v", err)
		}
		// Refuse to buy until we actually have a fee quote from the VSP.
		// Mainnet previously published the ticket anyway and then failed
		// feeaddress (fee > MaxFee), leaving a live ticket with no fee tx.
		ctx, _ := asset.ShutdownContextWithCancel()
		pct, err := vspClient.FeePercentage(ctx)
		if err != nil {
			return nil, fmt.Errorf("cannot fetch VSP fee percentage from %s: %w", vspHost, err)
		}
		if err := asset.checkVSPFeeAgainstMax(pct); err != nil {
			return nil, err
		}
	}

	networkBackend, err := asset.Internal().DCR.NetworkBackend()
	if err != nil {
		return nil, err
	}

	defer asset.holdUnlock()()
	err = asset.unlockHeld(passphrase)
	if err != nil {
		return nil, utils.TranslateError(err)
	}

	// The VSP fee flow moved from FeePercent/Process callbacks to passing the
	// VSP client directly on the request; the wallet processes the fee
	// internally. CoinShuffle++ mixed split buying is disabled in Skarb (mixer
	// removed), so tickets are purchased directly from the source account.
	request := &w.PurchaseTicketsRequest{
		Count:         int(numTickets),
		SourceAccount: uint32(account),
		ChangeAccount: uint32(account),
		MinConf:       asset.RequiredConfirmations(),
		VSPClient:     vspClient,

		// VotingAccount used to derive addresses for specifying voting rights.
		// It is used when VotingAddress == nil, or Mixing == true
		VotingAccount: uint32(account),
		Mixing:        false,
	}

	ctx, _ := asset.ShutdownContextWithCancel()
	ticketsResponse, err := asset.Internal().DCR.PurchaseTickets(ctx, networkBackend, request)
	// Tickets may already be on-chain when the VSP fee step fails. Keep the
	// hashes so the UI can show "bought N" instead of pretending nothing
	// happened (the previous `if err != nil { return nil, err }` dropped them).
	var hashes []*chainhash.Hash
	if ticketsResponse != nil {
		hashes = ticketsResponse.TicketHashes
	}
	if err != nil && len(hashes) > 0 {
		// Still unlocked here: retry unpaid fees with fresh UTXO
		// selection before the deferred lock (if any) runs.
		if retryErr := asset.ProcessUnpaidVSPTickets(); retryErr != nil {
			log.Warnf("retry unpaid VSP fees after purchase: %v", retryErr)
		}
		return hashes, fmt.Errorf("tickets published but VSP fee failed: %w", err)
	}
	return hashes, err
}

// ErrNoVSPRecord reports that this wallet holds no VSP record for a ticket.
// It means only that: the wallet did not register the ticket with a VSP
// itself. A ticket bought solo looks exactly like one bought through a VSP on
// another device and merely observed here, so callers must not present this
// as "bought solo".
var ErrNoVSPRecord = errors.New("no local vsp record for ticket")

// VSPTicketRecord returns what the wallet database itself knows about a
// ticket's VSP: the host, the fee transaction and whether the VSP confirmed
// it. It reads the database only — no private key, no network — so it works
// on a locked wallet, which is the normal state while browsing.
//
// VSPTicketInfo below answers a different question (what does the VSP say
// right now) and needs both the voting key and the network for it. Using that
// one to fill a details card meant the card asked for a signature it did not
// need, got ErrWalletLocked, and displayed "not available" for a ticket the
// wallet had a perfectly good record of.
func (asset *Asset) VSPTicketRecord(hash string) (*VSPTicketInfo, error) {
	if !asset.WalletOpened() {
		return nil, utils.ErrDCRNotInitialized
	}

	ticketHash, err := chainhash.NewHashFromStr(hash)
	if err != nil {
		return nil, err
	}

	ctx, _ := asset.ShutdownContextWithCancel()
	data, err := asset.Internal().DCR.VSPTicket(ctx, ticketHash)
	if err != nil {
		if errors.Is(err, errors.NotExist) {
			log.Infof("VSPTicketRecord: no udb row for ticket %s", hash)
			return nil, ErrNoVSPRecord
		}
		log.Warnf("VSPTicketRecord: reading ticket %s: %v", hash, err)
		return nil, err
	}

	// Host lives in a sidecar vsphost bucket keyed by VSPHostID. A missing
	// or reset host row used to make VSPHostForTicket return NotExist, and
	// the details card then said "no record" even though FeeHash was
	// sitting in the ticket row. Keep the fee; fill host from the row or
	// the last-used / builtin VSP.
	host := strings.TrimSpace(data.Host)
	if host == "" {
		host = asset.vspHostHint()
		log.Infof("VSPTicketRecord: ticket %s has fee %s but empty host; using %q",
			hash, data.FeeHash, host)
	}
	info := &VSPTicketInfo{
		VSP:            host,
		FeeTxStatus:    VSPFeeStatus(data.FeeTxStatus),
		ConfirmedByVSP: data.FeeTxStatus == uint32(VSPFeeProcessConfirmed),
	}
	if data.FeeHash != (chainhash.Hash{}) {
		info.FeeTxHash = data.FeeHash.String()
	}
	return info, nil
}

// VSPTicketInfo returns vsp-related info for a given ticket. Returns an error
// if the ticket is not yet assigned to a VSP.
func (asset *Asset) VSPTicketInfo(hash string) (*VSPTicketInfo, error) {
	if !asset.WalletOpened() {
		return nil, utils.ErrDCRNotInitialized
	}

	// Cannot query an VSPTicketInfo api if the current instance wallet is locked.
	if asset.IsLocked() {
		log.Warnf("cannot query any ticket info when the wallet is locked")
		return nil, errors.New(utils.ErrWalletLocked)
	}

	ticketHash, err := chainhash.NewHashFromStr(hash)
	if err != nil {
		return nil, err
	}

	// Read the VSP info for this ticket from the wallet db.
	ctx, _ := asset.ShutdownContextWithCancel()
	ticket, err := asset.Internal().DCR.NewVSPTicket(ctx, ticketHash)
	if err != nil {
		return nil, err
	}

	walletTicketInfo, err := ticket.VSPTicketInfo(ctx)
	if err != nil {
		log.Warnf("unable to getWallet info using ticket: %s Error: %v", hash, err)
		return nil, err
	}

	ticketInfo := &VSPTicketInfo{
		VSP:         walletTicketInfo.Host,
		FeeTxHash:   walletTicketInfo.FeeHash.String(),
		FeeTxStatus: VSPFeeStatus(walletTicketInfo.FeeTxStatus),
	}

	// Pay/retry from the ticket's own commitment account, not the
	// auto-buyer setting — a manual buy from account 2 must not retry
	// the fee from account 0.
	feeAcct := asset.vspFeeAccount(ctx, ticket)
	vspClient, err := asset.VSPClient(feeAcct, walletTicketInfo.Host, walletTicketInfo.PubKey)
	if err != nil {
		log.Warnf("unable to connect to host: %s Error: %v", walletTicketInfo.Host, err)
		return ticketInfo, nil
	}

	req := vspd.TicketStatusRequest{
		TicketHash: ticket.Hash().String(),
	}

	vspTicketStatus, err := vspClient.TicketStatus(ctx, req, ticket.CommitmentAddr())
	if err != nil {
		log.Warnf("unable to get vsp ticket: %s Error: %v", hash, err)
		return ticketInfo, nil
	}

	// Sanity check and log any observed discrepancies.
	if ticketInfo.FeeTxHash != vspTicketStatus.FeeTxHash {
		log.Warnf("wallet fee tx hash %s differs from vsp fee tx hash %s for ticket %s",
			ticketInfo.FeeTxHash, vspTicketStatus.FeeTxHash, ticketHash)
	}

	ticketInfo.VSPTicket = ticket
	ticketInfo.Client = vspClient
	ticketInfo.FeeTxHash = vspTicketStatus.FeeTxHash
	ticketInfo.ConfirmedByVSP = vspTicketStatus.TicketConfirmed

	return ticketInfo, nil
}

// ProcessUnpaidVSPTickets retries VSP fee payment for every live ticket this
// wallet registered with a VSP whose fee is not confirmed. Requires an
// unlocked wallet (voting key + signed feeaddress request).
func (asset *Asset) ProcessUnpaidVSPTickets() error {
	if !asset.WalletOpened() {
		return utils.ErrDCRNotInitialized
	}
	if asset.IsLocked() {
		return errors.New(utils.ErrWalletLocked)
	}

	ctx, _ := asset.ShutdownContextWithCancel()
	var lastErr error
	seen := make(map[chainhash.Hash]struct{})
	for _, st := range []int{
		int(VSPFeeProcessStarted),
		int(VSPFeeProcessErrored),
		int(VSPFeeProcessPaid),
	} {
		hashes, err := asset.Internal().DCR.GetVSPTicketsByFeeStatus(ctx, st)
		if err != nil {
			return err
		}
		for i := range hashes {
			h := hashes[i]
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			if err := asset.processOneUnpaidVSPTicket(ctx, &h); err != nil {
				log.Errorf("ProcessUnpaidVSPTickets: fee for %s: %v", h, err)
				lastErr = err
			}
		}
	}
	return lastErr
}

// UnlockWallet opens the spending key and then re-attaches VSP records
// for live tickets the VSP already knows (seed restore / missing host
// row). Solo tickets are not registered.
func (asset *Asset) UnlockWallet(privPass string) error {
	privPass = strings.TrimSpace(privPass)
	if err := asset.Wallet.UnlockWallet(privPass); err != nil {
		return err
	}
	go func() {
		if err := asset.RecoverUnregisteredVSPTickets(); err != nil {
			log.Warnf("[%d] post-unlock RecoverUnregisteredVSPTickets: %v", asset.ID, err)
			return
		}
		log.Infof("[%d] post-unlock VSP recover finished", asset.ID)
	}()
	return nil
}

// RecoverUnregisteredVSPTickets resumes VSP fee payment for tickets this
// wallet already tied to a VSP, and for unmanaged tickets the VSP itself
// already knows (ticketstatus). It does NOT call Process() on unknown
// tickets: vspd feeaddress accepts any votable ticket, so that would
// register solo/Direct-buy tickets and pay a fee without the user asking.
// Requires an unlocked wallet.
func (asset *Asset) RecoverUnregisteredVSPTickets() error {
	if !asset.WalletOpened() {
		return utils.ErrDCRNotInitialized
	}
	if asset.IsLocked() {
		return errors.New(utils.ErrWalletLocked)
	}

	ctx, _ := asset.ShutdownContextWithCancel()
	targets := asset.recoverVSPTargets()
	if len(targets) == 0 {
		log.Warnf("RecoverUnregisteredVSPTickets: no VSP to recover against")
	} else {
		tickets, err := asset.Internal().DCR.UnprocessedTickets(ctx)
		if err != nil {
			return err
		}
		log.Infof("RecoverUnregisteredVSPTickets: %d unmanaged live tickets, %d VSP target(s)",
			len(tickets), len(targets))
		if len(tickets) > 0 {
			// A client pays from its own account: each ticket's fee comes from
			// the account that bought it.
			byAcct := make(map[int32][]*w.VSPTicket)
			for _, ticket := range tickets {
				acct := asset.vspFeeAccount(ctx, ticket)
				byAcct[acct] = append(byAcct[acct], ticket)
			}
			for _, t := range targets {
				log.Infof("Checking %d unmanaged tickets against %s (skip if VSP does not know them)",
					len(tickets), t.host)
				for acct, tickets := range byAcct {
					client, err := asset.VSPClient(acct, t.host, t.pubKey)
					if err != nil {
						log.Warnf("RecoverUnregisteredVSPTickets: client %s: %v", t.host, err)
						break
					}
					if err := client.ProcessManagedTickets(ctx, tickets); err != nil {
						log.Warnf("ProcessManagedTickets %s: %v", t.host, err)
					}
				}
			}
		}
	}
	asset.invalidateVSPFeeCache()
	err := asset.ProcessUnpaidVSPTickets()
	if recErr := asset.ReconcileVSPFeeTransactions(); recErr != nil {
		log.Warnf("ReconcileVSPFeeTransactions: %v", recErr)
	}
	return err
}

type vspTarget struct {
	host   string
	pubKey []byte
}

// recoverVSPTargets is every VSP we can ask about unmanaged tickets:
// last-used, auto-buyer, builtin, saved, then the in-memory list.
// ProcessManagedTickets skips tickets the VSP does not already know,
// so trying more than one host will not hijack solo tickets.
func (asset *Asset) recoverVSPTargets() []vspTarget {
	var out []vspTarget
	seen := make(map[string]bool)
	add := func(host string) {
		host = normalizeVSPHost(host)
		if host == "" || seen[host] {
			return
		}
		seen[host] = true
		if v := asset.vspByHost(host); v != nil && v.VspInfoResponse != nil && len(v.PubKey) > 0 {
			out = append(out, vspTarget{host: v.Host, pubKey: v.PubKey})
			return
		}
		info, err := vspInfo(host)
		if err != nil {
			log.Warnf("recoverVSPTargets: vspinfo %s: %v", host, err)
			return
		}
		out = append(out, vspTarget{host: host, pubKey: info.PubKey})
	}
	add(asset.LastUsedVSP())
	add(asset.AutoTicketsBuyerConfig().VspHost)
	for _, h := range recoverVSPHostCandidates(asset.NetType(), asset.getVSPDBData().SavedHosts) {
		add(h)
	}
	for _, v := range asset.KnownVSPs() {
		if v != nil {
			add(v.Host)
		}
	}
	return out
}

// recoverVSPHostCandidates is last-used/buyer-independent: builtin first,
// then user-saved hosts. Used when LastUsedVSP is empty (common after a
// VSP is removed from the picker) so recover still talks to our VSP.
func recoverVSPHostCandidates(net utils.NetworkType, saved []string) []string {
	out := append([]string{}, builtinVSPs(net)...)
	for _, h := range saved {
		h = normalizeVSPHost(h)
		if h == "" || containsHost(out, h) {
			continue
		}
		out = append(out, h)
	}
	return out
}

// vspHostHint is a display fallback when the ticket row has no host string.
func (asset *Asset) vspHostHint() string {
	if h := normalizeVSPHost(asset.LastUsedVSP()); h != "" {
		return h
	}
	if h := normalizeVSPHost(asset.AutoTicketsBuyerConfig().VspHost); h != "" {
		return h
	}
	if b := builtinVSPs(asset.NetType()); len(b) > 0 {
		return b[0]
	}
	return ""
}

// recoverVSPTarget is the first recoverVSPTargets entry (tests / callers
// that still want a single host).
func (asset *Asset) recoverVSPTarget() (string, []byte) {
	ts := asset.recoverVSPTargets()
	if len(ts) == 0 {
		return "", nil
	}
	return ts[0].host, ts[0].pubKey
}

func (asset *Asset) vspByHost(host string) *VSP {
	if host == "" {
		return nil
	}
	host = normalizeVSPHost(host)
	for _, v := range asset.KnownVSPs() {
		if v != nil && normalizeVSPHost(v.Host) == host {
			return v
		}
	}
	return nil
}

func (asset *Asset) processOneUnpaidVSPTicket(ctx context.Context, hash *chainhash.Hash) error {
	info, err := asset.VSPTicketInfo(hash.String())
	if err != nil || info == nil || info.Client == nil || info.VSPTicket == nil {
		if err != nil && err.Error() != utils.ErrWalletLocked {
			return err
		}
		return nil
	}
	if info.FeeTxStatus == VSPFeeProcessConfirmed && info.ConfirmedByVSP {
		return nil
	}
	return info.Client.Process(ctx, info.VSPTicket, nil)
}

// vspFeeAccount is the account that should pay (or retry) the VSP fee for
// this ticket: the ticket's own commitment account when known, otherwise
// the configured ticket-buyer account, otherwise default account 0.
func (asset *Asset) vspFeeAccount(ctx context.Context, ticket *w.VSPTicket) int32 {
	acct := asset.vspFeeAccountOf(ctx, ticket)
	if asset.checkTickets(uint32(acct)) != nil { // fees never come from the trading account
		return 0
	}
	return acct
}

func (asset *Asset) vspFeeAccountOf(ctx context.Context, ticket *w.VSPTicket) int32 {
	if ticket != nil {
		if addr := ticket.CommitmentAddr(); addr != nil {
			if known, err := asset.Internal().DCR.KnownAddress(ctx, addr); err == nil {
				if num, err := asset.Internal().DCR.AccountNumber(ctx, known.AccountName()); err == nil {
					return int32(num)
				}
			}
		}
	}
	if asset.IsTicketBuyerAccountSet() {
		return asset.AutoTicketsBuyerConfig().PurchaseAccount
	}
	return 0
}

// checkVSPFeeAgainstMax refuses a buy when the VSP's quoted percent of the
// current ticket price is already above the wallet fee cap. Saves publishing
// a ticket that receiveFeeAddress will then reject.
func (asset *Asset) checkVSPFeeAgainstMax(pct float64) error {
	if pct <= 0 {
		return fmt.Errorf("VSP reported invalid fee percentage %v", pct)
	}
	tp, err := asset.TicketPrice()
	if err != nil || tp == nil || tp.TicketPrice <= 0 {
		return nil
	}
	est := dcrutil.Amount(float64(tp.TicketPrice) * pct / 100.0)
	max := asset.vspMaxFee()
	if est > max {
		return fmt.Errorf("VSP fee (~%s at %.2f%%) exceeds wallet maximum %s", est, pct, max)
	}
	return nil
}

// StartTicketBuyer starts the automatic ticket buyer. The wallet
// should already be configured with the required parameters using
// asset.SetAutoTicketsBuyerConfig().
func (asset *Asset) StartTicketBuyer(passphrase string) error {
	if !asset.WalletOpened() {
		return utils.ErrDCRNotInitialized
	}

	// NOTE: the upstream Decred gate that required mixed+unmixed CoinShuffle++
	// accounts was removed — Skarb has no mixer, so MixedAccountNumber()/
	// UnmixedAccountNumber() are hard-coded -1 stubs and that gate would make
	// the ticket buyer impossible to start. Tickets are bought directly from
	// cfg.PurchaseAccount with Mixing:false (see runTicketBuyer/buyTicket).
	cfg := asset.AutoTicketsBuyerConfig()
	// An empty VspHost is a valid SOLO (Direct buy) config — "configured" is
	// signalled by the purchase account, not the host (TicketBuyerConfigIsSet).
	if cfg.PurchaseAccount < 0 {
		return errors.New("ticket buyer config not set for this wallet")
	}
	if err := asset.checkTickets(uint32(cfg.PurchaseAccount)); err != nil {
		return err
	}
	if cfg.BalanceToMaintain < 0 {
		return errors.New("Negative balance to maintain in ticket buyer config")
	}

	if asset.IsAutoTicketsPurchaseActive() {
		return errors.New("Ticket buyer already running")
	}

	defer asset.holdUnlock()()

	if err := asset.unlockHeld(passphrase); err != nil {
		return utils.TranslateError(err)
	}

	ctx, cancel := asset.ShutdownContextWithCancel()

	// Solo mode: leave cfg.VspClient nil — buyTicket's PurchaseTicketsRequest
	// then carries no VSPClient and the wallet's purchaseTickets natively
	// skips fee reservation/processing, deriving voting rights from the
	// purchase account (same mechanism as a manual Direct buy). The ticket
	// must be voted by a voting-enabled wallet holding this seed.
	if cfg.VspHost != "" {
		// Check the VSP.
		vspInfo, err := vspInfo(cfg.VspHost)
		if err != nil {
			cancel()
			return fmt.Errorf("error setting up vsp client: %v", err)
		}

		cfg.VspClient, err = asset.VSPClient(cfg.PurchaseAccount, cfg.VspHost, vspInfo.PubKey)
		if err != nil {
			cancel()
			log.Errorf("[%d] VSP Client instance failed error: %v", asset.ID, err)
			return errors.New("VSP Client failed to start due to incorrect configuration")
		}
		pct, err := cfg.VspClient.FeePercentage(ctx)
		if err != nil {
			cancel()
			return fmt.Errorf("cannot fetch VSP fee percentage from %s: %w", cfg.VspHost, err)
		}
		if err := asset.checkVSPFeeAgainstMax(pct); err != nil {
			cancel()
			return err
		}
	}

	// Mark the buyer active only after everything that can fail has succeeded;
	// otherwise IsAutoTicketsPurchaseActive() (which just checks this field !=
	// nil) would report it running with no goroutine and wedge future starts.
	asset.cancelAutoTicketBuyerMu.Lock()
	if asset.cancelAutoTicketBuyer != nil { // started meanwhile
		asset.cancelAutoTicketBuyerMu.Unlock()
		cancel()
		return errors.New("Ticket buyer already running")
	}
	asset.cancelAutoTicketBuyer = cancel
	asset.cancelAutoTicketBuyerMu.Unlock()

	release := asset.holdUnlock() // the run's own
	go func() {
		defer release()
		defer func() { asset.holdForVSPFees(cfg.bought) }()
		log.Infof("[%d] Running ticket buyer", asset.ID)
		if err := asset.RecoverUnregisteredVSPTickets(); err != nil {
			log.Warnf("[%d] Recover unregistered VSP tickets: %v", asset.ID, err)
		}

		if err := asset.runTicketBuyer(ctx, passphrase, cfg); err != nil {
			if ctx.Err() != nil {
				log.Errorf("[%d] Ticket buyer instance canceled", asset.ID)
			} else {
				log.Errorf("[%d] Ticket buyer instance errored: %v", asset.ID, err)
			}
		}

		// A run that was stopped is no longer the current one: a new run may
		// have started since.
		asset.cancelAutoTicketBuyerMu.Lock()
		defer asset.cancelAutoTicketBuyerMu.Unlock()
		if ctx.Err() == nil {
			cancel()
			asset.cancelAutoTicketBuyer = nil
		}
	}()

	return nil
}

// runTicketBuyer executes the ticket buyer with the passphrase that
// StartTicketBuyer validated.
func (asset *Asset) runTicketBuyer(ctx context.Context, passphrase string, cfg *TicketBuyerConfig) error {
	c := asset.Internal().DCR.NtfnServer.MainTipChangedNotifications()
	defer c.Done()

	ctx, outerCancel := context.WithCancel(ctx)
	defer outerCancel()
	var fatal error
	var fatalMu sync.Mutex

	var nextIntervalStart, expiry int32
	var cancels []func()
	for {
		select {
		case <-ctx.Done():
			defer outerCancel()
			fatalMu.Lock()
			err := fatal
			fatalMu.Unlock()
			if err != nil {
				return err
			}
			return ctx.Err()
		case n := <-c.C:
			if len(n.AttachedBlocks) == 0 {
				continue
			}

			tip := n.AttachedBlocks[len(n.AttachedBlocks)-1]
			w := asset.Internal().DCR

			// Don't perform any actions while transactions are not synced through
			// the tip block.
			rp, err := w.RescanPoint(ctx)
			if err != nil {
				return err
			}
			if rp != nil {
				log.Debugf("[%d] Skipping autobuyer actions: transactions are not synced", asset.ID)
				continue
			}

			tipHeader, err := w.BlockHeader(ctx, tip)
			if err != nil {
				log.Error(err)
				continue
			}
			height := int32(tipHeader.Height)

			// Cancel any ongoing ticket purchases which are buying
			// at an old ticket price or are no longer able to
			// create mined tickets the window.
			if height+2 >= nextIntervalStart {
				for i, cancel := range cancels {
					cancel()
					cancels[i] = nil
				}
				cancels = cancels[:0]

				intervalSize := int32(w.ChainParams().StakeDiffWindowSize)
				currentInterval := height / intervalSize
				nextIntervalStart = (currentInterval + 1) * intervalSize

				// Skip this purchase when no more tickets may be purchased in the interval and
				// the next sdiff is unknown.  The earliest any ticket may be mined is two
				// blocks from now, with the next block containing the split transaction
				// that the ticket purchase spends.
				if height+2 == nextIntervalStart {
					log.Debugf("[%d] Skipping purchase: next sdiff interval starts soon", asset.ID)
					continue
				}
				// Set expiry to prevent tickets from being mined in the next
				// sdiff interval.  When the next block begins the new interval,
				// the ticket is being purchased for the next interval; therefore
				// increment expiry by a full sdiff window size to prevent it
				// being mined in the interval after the next.
				expiry = nextIntervalStart
				if height+1 == nextIntervalStart {
					expiry += intervalSize
				}
			}

			// Get the account balance to determine how many tickets to buy
			bal, err := asset.GetAccountBalance(cfg.PurchaseAccount)
			if err != nil {
				return err
			}

			spendable := bal.Spendable.ToInt()
			if spendable < cfg.BalanceToMaintain {
				log.Debugf("[%d] Skipping purchase: low available balance", asset.ID)
				continue
			}

			spendable -= cfg.BalanceToMaintain
			sdiff, err := asset.Internal().DCR.NextStakeDifficultyAfterHeader(ctx, tipHeader)
			if err != nil {
				return err
			}

			buy := int(dcrutil.Amount(spendable) / sdiff)
			if buy == 0 {
				log.Debugf("[%d] Skipping purchase: low available balance", asset.ID)
				continue
			}
			if max := int(w.ChainParams().MaxFreshStakePerBlock); max > 0 && buy > max {
				buy = max
			}

			cancelCtx, cancel := context.WithCancel(ctx)
			cancels = append(cancels, cancel)
			// One PurchaseTickets(Count=N) like a manual multi-buy: one
			// split, N tickets, N VSP fees, all in the mempool together.
			// Count=1-per-loop plus RequiredConfirmations (2 on mainnet)
			// was stretching auto-buy across one ticket per 1–2 blocks.
			if err := asset.buyTickets(cancelCtx, passphrase, sdiff, expiry, cfg, buy); err != nil {
				switch {
				case errors.Is(err, errors.InsufficientBalance):
				case errors.Is(err, context.Canceled):
				case errors.Is(err, context.DeadlineExceeded):
				default:
					log.Errorf("[%d] Ticket purchasing failed: %v", asset.ID, err)
				}
				if errors.Is(err, errors.Passphrase) {
					fatalMu.Lock()
					fatal = err
					fatalMu.Unlock()
					outerCancel()
				}
			}
		}
	}
}

// buyTickets purchases count tickets in one PurchaseTickets call (one split).
func (asset *Asset) buyTickets(ctx context.Context, passphrase string, sdiff dcrutil.Amount, expiry int32, cfg *TicketBuyerConfig, count int) error {
	ctx, task := trace.NewTask(ctx, "ticketbuyer.buy")
	defer task.End()

	if count < 1 {
		return nil
	}

	if len(passphrase) > 0 && asset.IsLocked() {
		err := asset.unlockHeld(passphrase)
		if err != nil {
			return utils.TranslateError(err)
		}
	}

	networkBackend, err := asset.Internal().DCR.NetworkBackend()
	if err != nil {
		return err
	}

	if !asset.IsTicketBuyerAccountSet() {
		return utils.ErrTicketPurchaseAccMissing
	}
	// Asked at each purchase: trading may be turned on while the buyer runs.
	if err := asset.checkTickets(uint32(cfg.PurchaseAccount)); err != nil {
		return err
	}

	// Same shape as a manual multi-buy: one split funds every ticket (and
	// each VSP fee) in this window. Mixing is disabled (mixer removed).
	request := &w.PurchaseTicketsRequest{
		Count:         count,
		SourceAccount: uint32(cfg.PurchaseAccount),
		ChangeAccount: uint32(cfg.PurchaseAccount),
		Expiry:        expiry,
		MinConf:       asset.RequiredConfirmations(),
		VSPClient:     cfg.VspClient,

		// VotingAccount used to derive addresses for specifying voting rights.
		// It is used when VotingAddress == nil, or Mixing == true
		VotingAccount: uint32(cfg.PurchaseAccount),
		Mixing:        false,
	}

	tix, err := asset.Internal().DCR.PurchaseTickets(ctx, networkBackend, request)
	if tix != nil {
		for _, hash := range tix.TicketHashes {
			log.Infof("[%d] Purchased ticket %v at stake difficulty %v", asset.ID, hash, sdiff)
			cfg.bought = append(cfg.bought, *hash)
		}
	}

	return err
}

// IsAutoTicketsPurchaseActive returns true if ticket buyer is active.
func (asset *Asset) IsAutoTicketsPurchaseActive() bool {
	asset.cancelAutoTicketBuyerMu.Lock()
	defer asset.cancelAutoTicketBuyerMu.Unlock()
	return asset.cancelAutoTicketBuyer != nil
}

// StopAutoTicketsPurchase stops the automatic ticket buyer.
func (asset *Asset) StopAutoTicketsPurchase() error {
	asset.cancelAutoTicketBuyerMu.Lock()
	defer asset.cancelAutoTicketBuyerMu.Unlock()

	if asset.cancelAutoTicketBuyer == nil {
		return errors.New(utils.ErrInvalid)
	}

	asset.cancelAutoTicketBuyer()
	asset.cancelAutoTicketBuyer = nil
	return nil
}

// SetAutoTicketsBuyerConfig sets ticket buyer config for the asset.
func (asset *Asset) SetAutoTicketsBuyerConfig(vspHost string, purchaseAccount int32, amountToMaintain int64) {
	asset.SetLongConfigValueForKey(sharedW.TicketBuyerATMConfigKey, amountToMaintain)
	asset.SetInt32ConfigValueForKey(sharedW.TicketBuyerAccountConfigKey, purchaseAccount)
	asset.SetStringConfigValueForKey(sharedW.TicketBuyerVSPHostConfigKey, vspHost)
}

// AutoTicketsBuyerConfig returns the previously set ticket buyer config for
// the asset.
func (asset *Asset) AutoTicketsBuyerConfig() *TicketBuyerConfig {
	btm := asset.ReadLongConfigValueForKey(sharedW.TicketBuyerATMConfigKey, -1)
	accNum := asset.ReadInt32ConfigValueForKey(sharedW.TicketBuyerAccountConfigKey, -1)
	vspHost := asset.ReadStringConfigValueForKey(sharedW.TicketBuyerVSPHostConfigKey, "")

	return &TicketBuyerConfig{
		VspHost:           vspHost,
		PurchaseAccount:   accNum,
		BalanceToMaintain: btm,
	}
}

// TicketBuyerConfigIsSet checks if ticket buyer config is set for the asset.
// The signal is the purchase account, NOT the VSP host: an empty host is a
// valid SOLO (Direct buy) configuration, while ClearTicketBuyerConfig resets
// the account to -1. Keying off the host would make a saved solo config look
// unconfigured (the toggle would re-open the settings modal forever).
func (asset *Asset) TicketBuyerConfigIsSet() bool {
	return asset.ReadInt32ConfigValueForKey(sharedW.TicketBuyerAccountConfigKey, -1) != -1
}

// IsTicketBuyerAccountSet checks if ticket buyer account is set for the asset.
func (asset *Asset) IsTicketBuyerAccountSet() bool {
	return asset.ReadInt32ConfigValueForKey(sharedW.TicketBuyerAccountConfigKey, -1) != -1
}

// ClearTicketBuyerConfig clears the wallet's ticket buyer config.
func (asset *Asset) ClearTicketBuyerConfig(_ int) error {
	asset.SetLongConfigValueForKey(sharedW.TicketBuyerATMConfigKey, -1)
	asset.SetInt32ConfigValueForKey(sharedW.TicketBuyerAccountConfigKey, -1)
	asset.SetStringConfigValueForKey(sharedW.TicketBuyerVSPHostConfigKey, "")

	return nil
}

// NextTicketPriceRemaining returns the remaning time in seconds of a ticket for the next block,
// if secs equal 0 is imminent
func (asset *Asset) NextTicketPriceRemaining() (secs int64, err error) {
	params, er := utils.DCRChainParams(asset.NetType())
	if er != nil {
		secs, err = -1, er
		return
	}
	bestBestBlock := asset.GetBestBlock()
	idxBlockInWindow := int(int64(bestBestBlock.Height)%params.StakeDiffWindowSize) + 1
	blockTime := params.TargetTimePerBlock.Nanoseconds()
	windowSize := params.StakeDiffWindowSize
	x := (windowSize - int64(idxBlockInWindow)) * blockTime
	if x == 0 {
		secs, err = 0, nil
		return
	}
	secs, err = int64(time.Duration(x).Seconds()), nil
	return
}

// UnspentUnexpiredTickets returns all Unmined, Immature and Live tickets.
func (asset *Asset) UnspentUnexpiredTickets() ([]*sharedW.Transaction, error) {
	var tickets []*sharedW.Transaction
	for _, filter := range []int32{TxFilterUnmined, TxFilterImmature, TxFilterLive} {
		tx, err := asset.GetTransactionsRaw(0, 0, filter, true, "")
		if err != nil {
			return nil, err
		}

		tickets = append(tickets, tx...)
	}

	return tickets, nil
}
