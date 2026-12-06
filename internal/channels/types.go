package channels

import "encoding/json"

const (
	ProtocolName = "payment channel"
	Originator   = "anvil"

	StateOpened               = "opened"
	StateAwaitingConfirmation = "awaiting-confirmation"
	StateActive               = "active"
	StateClosing              = "closing"
	StateClosed               = "closed"
	StateRefunded             = "refunded"
)

type Config struct {
	Enabled            bool
	CloseMarginBlocks  uint32
	DefaultLockBlocks  uint32
	MaxLockBlocks      uint32
	MinFeeSatoshis     uint64
	MinOutputSatoshis  uint64
	MaxPendingPerPayer int
	MaxPending         int
	MaxChannels        int
	OpenExpirySeconds  int64
	MaxBEEFBytes       int
	// StaleTipMinutes: a paid update is refused when the header tip is older (K1).
	StaleTipMinutes int
	// TerminalKeepBlocks: a terminal record is deleted this many blocks after
	// its close confirmed (K3).
	TerminalKeepBlocks int
}

func (c Config) MinLockBlocks() uint32 { return 2*c.CloseMarginBlocks + 6 }

type Terms struct {
	NodeIdentityKey   string `json:"nodeIdentityKey"`
	MinDeposit        uint64 `json:"minDeposit"`
	MinFee            uint64 `json:"minFee"`
	MinLock           uint32 `json:"minLock"`
	MaxLock           uint32 `json:"maxLock"`
	CloseMarginBlocks uint32 `json:"closeMarginBlocks"`
	MinConfirmations  uint32 `json:"minConfirmations"`
}

type OpenRequest struct {
	ChannelID        string `json:"channelId"`
	PayerIdentityKey string `json:"payerIdentityKey"`
	DepositTxID      string `json:"depositTxid"`
	DepositVout      uint32 `json:"depositVout"`
	DepositValue     uint64 `json:"depositValue"`
	RefundLockTime   uint32 `json:"refundLockTime"`
	Fee              uint64 `json:"fee"`
}

type OpenResponse struct {
	ChannelID string `json:"channelId"`
	RefundSig string `json:"refundSig"`
}

type FundResponse struct {
	ChannelID string `json:"channelId"`
	State     string `json:"state"`
}

type Update struct {
	ChannelID string `json:"channelId"`
	Sequence  uint64 `json:"seq"`
	Amount    uint64 `json:"amount"`
	Signature string `json:"signature"`
	// Price is the route's price for the request the update pays for; the
	// debit (amount − lastAmount) must cover it. Zero skips the check.
	Price uint64 `json:"-"`
}

type Status struct {
	State           string `json:"state"`
	CreditedDeposit uint64 `json:"creditedDeposit"`
	NodeAmount      uint64 `json:"nodeAmount"`
	LastSequence    uint64 `json:"lastSeq"`
	LockHeight      uint32 `json:"lockHeight"`
}

type Record struct {
	ChannelID        string `json:"channelId"`
	PayerIdentityKey string `json:"payerIdentityKey"`
	PayerKey         string `json:"payerKey"`
	NodeKey          string `json:"nodeKey"`
	DepositTxID      string `json:"depositTxid"`
	DepositVout      uint32 `json:"depositVout"`
	DepositValue     uint64 `json:"depositValue"`
	DepositBEEF      []byte `json:"depositBeef,omitempty"`
	RefundLockTime   uint32 `json:"refundLockTime"`
	Fee              uint64 `json:"fee"`
	RefundSignature  string `json:"refundSig"`
	State            string `json:"state"`
	OpenedAt         int64  `json:"openedAt"`
	ConfirmationBEEF []byte `json:"confirmationBeef,omitempty"`
	// Confirmed is set once the deposit, or its reissued twin, has confirmed.
	// A refund signature then protects real funds, so the record is never
	// pruned as an unconfirmed channel again (CH2-P2).
	Confirmed       bool   `json:"confirmed,omitempty"`
	LastSequence    uint64 `json:"lastSeq"`
	LastAmount      uint64 `json:"lastAmount"`
	LatestSignature string `json:"latestSig,omitempty"`
	CloseDueHeight  uint32 `json:"closeDueHeight"`
	CloseTxID       string `json:"closeTxid,omitempty"`
	// CloseTx is the broadcast close, raw hex, stored before the first
	// broadcast so a restart rebroadcasts the same bytes (CH2-B).
	CloseTx string `json:"closeTx,omitempty"`
	// CloseBroadcastHeight is the estimated height (the header tip, or the
	// clock-based estimate when the tip is frozen) at the last accepted
	// broadcast, so it can be ahead of the real tip; the scheduler rebroadcasts
	// once per new estimated block until the proof is held.
	CloseBroadcastHeight uint32 `json:"closeBroadcastHeight,omitempty"`
	// CloseBEEF is the close with its merkle proof, set when the record closes.
	CloseBEEF []byte `json:"closeBeef,omitempty"`
	// ReturnMarked: the operator chose to return the whole deposit (CH2-E).
	ReturnMarked bool `json:"returnMarked,omitempty"`
	// EarningsInserted: the close output is in the earnings pot (CH2-C).
	EarningsInserted bool `json:"earningsInserted,omitempty"`
	// EarningsRefused: the earnings wallet conclusively refused the close
	// output; the scheduler tried once and does not retry (CH2-C3). The
	// output stays spendable by the node key the close pays.
	EarningsRefused bool `json:"earningsRefused,omitempty"`
	// CloseConfirmedHeight is the block height of the close proof, set when the
	// record closes; terminal retirement counts from it (K3).
	CloseConfirmedHeight uint32 `json:"closeConfirmedHeight,omitempty"`

	// In-memory copies drop the BEEFs (CH2-P7); these remember the file holds them.
	depositOnDisk      bool
	confirmationOnDisk bool
	closeOnDisk        bool
	payloadGen         uint64 // a store-wide version, set by every stored write; lets a reader prove its copy is current
}

func cloneRecord(r *Record) *Record {
	if r == nil {
		return nil
	}
	raw, _ := json.Marshal(r)
	var out Record
	_ = json.Unmarshal(raw, &out)
	out.depositOnDisk, out.confirmationOnDisk, out.closeOnDisk, out.payloadGen = r.depositOnDisk, r.confirmationOnDisk, r.closeOnDisk, r.payloadGen
	return &out
}
