package capbox

// PaidSendRequest is a paid queue send after the shared payment gate has
// verified the transaction. Each PaidOutput retains its transaction index.
type PaidSendRequest struct {
	ID            string
	TxID          string // the verified payment's transaction ID, hex
	QuoteID       string
	Body          []byte
	PaidOutputs   []PaidOutput
	NodeFeeOutput int
}

type PaidOutput struct {
	Index    int
	Script   []byte
	Satoshis uint64
}
