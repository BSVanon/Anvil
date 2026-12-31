package wallet

// The complete set of nonempty ScanDetail.Error values. Never include a cause
// or any other input in these strings.
const (
	scanUnconfirmed         = "unconfirmed — need merkle proof for BEEF"
	scanRawUnavailable      = "raw transaction unavailable"
	scanRawInvalidHex       = "raw transaction is not valid hex"
	scanRawWrongTxID        = "raw transaction does not match its txid"
	scanRawUnparseable      = "raw transaction could not be parsed"
	scanHeightOutOfRange    = "block height exceeds uint32 range"
	scanProofUnavailable    = "proof unavailable"
	scanBEEFFailed          = "could not build BEEF"
	scanInvoiceMismatch     = "output does not pay the invoice address"
	scanPendingClearFailed  = "payment was inserted but its pending marker could not be cleared"
	scanKnownClearFailed    = "known payment's pending marker could not be cleared"
	scanLeftWallet          = "left the wallet during the scan"
	scanSweepPending        = "sweep pending, retried on the next scan"
	scanWalletReadFailed    = "wallet read failed"
	scanWalletRefused       = "wallet refused the coin"
	scanWalletStorageFailed = "wallet storage failed"
	scanSweepFailed         = "could not complete the sweep"
	scanProofNotVerified    = "proof not verified against this node's block headers"
	scanInternalizeFailed   = "could not internalize coin"
)
