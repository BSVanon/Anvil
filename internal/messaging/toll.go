package messaging

import "encoding/hex"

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

// checked returns the receipt when its fields are well formed and nil when
// not, so a malformed receipt in a named-home copy is dropped, not stored.
func (t *TollReceipt) checked() *TollReceipt {
	if t == nil || len(t.TxID) != 64 || len(t.SenderIdentityKey) != 66 || t.Vout < 0 ||
		len(t.DerivationPrefix) == 0 || len(t.DerivationPrefix) > 128 ||
		len(t.DerivationSuffix) == 0 || len(t.DerivationSuffix) > 128 {
		return nil
	}
	for _, field := range []string{t.TxID, t.SenderIdentityKey} {
		if _, err := hex.DecodeString(field); err != nil {
			return nil
		}
	}
	kept := *t
	return &kept
}
