package messaging

// TollReceipt is what a paid queue's owner needs to internalize the toll
// output: the paying transaction and output and the BRC-29 derivation data.
// The node's queue sink sets it, only on a toll delivery. It lives on the
// stored message, not on Message, the gossip wire type.
type TollReceipt struct {
	TxID              string `json:"txid"`
	Vout              int    `json:"vout"`
	Satoshis          uint64 `json:"satoshis"`
	DerivationPrefix  string `json:"derivationPrefix"`
	DerivationSuffix  string `json:"derivationSuffix"`
	SenderIdentityKey string `json:"senderIdentityKey"`
}
