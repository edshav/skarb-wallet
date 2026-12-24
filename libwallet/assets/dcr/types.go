package dcr

import (
	"fmt"

	vspd "github.com/decred/vspd/types/v2"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-wallet/wallet"
	"github.com/monetarium/monetarium-wallet/wallet/udb"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
)

// Amount implements the Asset amount interface for the DCR asset
type Amount dcrutil.Amount

// ToCoin returns the float64 version of the DCR formatted asset amount.
func (a Amount) ToCoin() float64 {
	return dcrutil.Amount(a).ToCoin()
}

// String returns the string version of the DCR formatted asset amount.
func (a Amount) String() string {
	return dcrutil.Amount(a).String()
}

// MulF64 multiplys the Amount with the provided float64 value.
func (a Amount) MulF64(f float64) sharedW.AssetAmount {
	return Amount(dcrutil.Amount(a).MulF64(f))
}

// ToInt return the original unformatted amount DCRs
func (a Amount) ToInt() int64 {
	return int64(dcrutil.Amount(a))
}

const (
	AddressGapLimit       uint32 = 20
	ImportedAccountNumber        = udb.ImportedAddrAccount
	DefaultAccountNum            = udb.DefaultAccountNum
)

type AccountsIterator struct {
	currentIndex int
	accounts     []*sharedW.Account
}

type WalletsIterator struct {
	CurrentIndex int
	Wallets      []*Asset
}

type CSPPConfig struct {
	// Mixing option activates the new version of the coins mixer which is a
	// replacement of the old client-server mechanism. Now peer to peer
	// mechanism is in place. Ref: https://github.com/decred/dcrwallet/pull/2351
	Mixing             bool
	MixedAccount       uint32
	MixedAccountBranch uint32
	TicketSplitAccount uint32
	ChangeAccount      uint32
}

type AccountMixerNotificationListener struct {
	OnAccountMixerStarted func(walletID int)
	OnAccountMixerEnded   func(walletID int)
}

/** begin ticket-related types */

type TicketPriceResponse struct {
	TicketPrice int64
	Height      int32
}

type StakingOverview struct {
	All      int
	Unmined  int
	Immature int
	Live     int
	Voted    int
	Revoked  int
	Expired  int
}

// TicketBuyerConfig defines configuration parameters for running
// an automated ticket buyer.
type TicketBuyerConfig struct {
	VspHost           string
	PurchaseAccount   int32
	BalanceToMaintain int64

	// VspClient is the live VSP client used by the auto ticket buyer; it is
	// populated at runtime (not persisted) in PurchaseTickets.
	VspClient *wallet.VSPClient

	bought []chainhash.Hash // the tickets of the run this config was read for
}

// VSPFeeStatus represents the current fee status of a ticket.
type VSPFeeStatus uint8

const (
	// VSPFeeProcessStarted represents the state which process has being
	// called but fee still not paid.
	VSPFeeProcessStarted VSPFeeStatus = iota
	// VSPFeeProcessPaid represents the state where the process has being
	// paid, but not published.
	VSPFeeProcessPaid
	VSPFeeProcessErrored
	// VSPFeeProcessConfirmed represents the state where the fee has been
	// confirmed by the VSP.
	VSPFeeProcessConfirmed
)

// String returns a human-readable interpretation of the vsp fee status.
func (status VSPFeeStatus) String() string {
	switch udb.FeeStatus(status) {
	case udb.VSPFeeProcessStarted:
		return "fee process started"
	case udb.VSPFeeProcessPaid:
		return "fee paid"
	case udb.VSPFeeProcessErrored:
		return "fee payment errored"
	case udb.VSPFeeProcessConfirmed:
		return "fee confirmed by vsp"
	default:
		return fmt.Sprintf("invalid fee status %d", status)
	}
}

// VSPTicketInfo is information about a ticket that is assigned to a VSP.
type VSPTicketInfo struct {
	VSP         string
	FeeTxHash   string
	FeeTxStatus VSPFeeStatus
	// Client defines the vsp client needed to process more tickets requests.
	// ConfirmedByVSP is nil if the ticket status could not be obtained
	// from the VSP, false if the VSP hasn't confirmed the fee and true
	// if the VSP has fully registered the ticket.
	ConfirmedByVSP bool
	// VoteChoices is only set if the ticket status was obtained from the
	// VSP.
	VoteChoices map[string]string

	// Client is the live VSP client for this ticket, used by the staking UI
	// to process the fee for an unprocessed ticket.
	Client *wallet.VSPClient

	VSPTicket *wallet.VSPTicket
}

/** end ticket-related types */

/** end politea proposal types */

/** begin vspd-related types */

type VSP struct {
	Host string
	*vspd.VspInfoResponse
}

// DirectBuyVSP is the sentinel picker entry for a direct (solo, no-VSP)
// ticket purchase. Host is empty — PurchaseTickets treats an empty host as
// "buy without a VSP". The embedded VspInfoResponse stays nil, so UI code
// must check IsDirectBuy() before dereferencing promoted fields (PubKey,
// FeePercentage, …).
var DirectBuyVSP = &VSP{Host: ""}

// IsDirectBuy reports whether this picker entry is the solo-purchase
// sentinel (no VSP involved).
func (v *VSP) IsDirectBuy() bool {
	return v != nil && v.Host == ""
}

/** end vspd-related types */

/** begin agenda types */

// Agenda lives in consensus.go: it is built locally from
// chainParams.Deployments. The legacy dcrdata-backed types (DcrdataAgenda)
// are gone with the dcrdata dependency itself — Monetarium has no dcrdata
// instance to query.

/** end agenda types */

// TreasuryKeyPolicy records the voting policy for treasury spend transactions
// by a particular key, and possibly for a particular ticket being voted on by a
// VSP.
type TreasuryKeyPolicy struct {
	PiKey      string `json:"pi_key"`
	TicketHash string `json:"ticket_hash"` // nil unless for per-ticket VSP policies
	Policy     string `json:"policy"`
}
