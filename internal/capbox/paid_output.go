package capbox

// PaidSendRequest is a paid queue send after the shared payment gate has
// verified the transaction. Each PaidOutput retains its transaction index.
type PaidSendRequest struct {
	ID            string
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
