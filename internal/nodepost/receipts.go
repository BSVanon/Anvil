package nodepost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	manualReceiptCap = 64
	manualReceiptAge = 30 * 24 * time.Hour
)

// ManualReceipt carries the response after the live entry has finished.
type ManualReceipt struct {
	Selection string    `json:"selection"`
	TxID      string    `json:"txid"`
	Fee       uint64    `json:"fee_satoshis"`
	Outpoints []string  `json:"outpoints"`
	Completed time.Time `json:"completed"`
	Checksum  string    `json:"checksum,omitempty"`
}

func (r ManualReceipt) checksum() string {
	r.Checksum = ""
	data, _ := json.Marshal(r)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (j journal) receiptsValid() bool {
	if len(j.Receipts) > manualReceiptCap {
		return false
	}
	seen := make(map[string]bool, len(j.Receipts))
	for _, r := range j.Receipts {
		if r.Selection == "" || seen[r.Selection] || !validTxID(r.TxID) ||
			r.Completed.IsZero() || len(r.Outpoints) == 0 || !validOutpoints(r.Outpoints) || r.Checksum != r.checksum() {
			return false
		}
		seen[r.Selection] = true
	}
	return true
}

func (p *Poster) ManualSnapshot(now time.Time) ([]Entry, []ManualReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, err := p.load()
	return j.Entries, recentReceipts(j.Receipts, now), err
}

func recentReceipts(receipts []ManualReceipt, now time.Time) []ManualReceipt {
	return slices.DeleteFunc(receipts, func(r ManualReceipt) bool {
		return now.Sub(r.Completed) >= manualReceiptAge
	})
}

func (j *journal) completeManual(entry Entry, winner Candidate, now time.Time) error {
	tx, err := atomicSubject(winner.Signed)
	if err != nil {
		return err
	}
	r := ManualReceipt{Selection: entry.Intent.Selection, TxID: winner.TxID, Fee: AdvertFee(tx),
		Outpoints: entry.Intent.Outpoints, Completed: now.UTC()}
	r.Checksum = r.checksum()
	j.Receipts = slices.DeleteFunc(recentReceipts(j.Receipts, now), func(old ManualReceipt) bool {
		return old.Selection == r.Selection
	})
	j.Receipts = append(j.Receipts, r)
	if len(j.Receipts) > manualReceiptCap {
		j.Receipts = j.Receipts[1:]
	}
	return nil
}

func AdvertFee(tx *transaction.Transaction) uint64 {
	if in, err := tx.TotalInputSatoshis(); err == nil && in >= tx.TotalOutputSatoshis() {
		return in - tx.TotalOutputSatoshis()
	}
	return 0
}
