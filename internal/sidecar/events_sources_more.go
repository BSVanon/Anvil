package sidecar

// Event families added after the first seven. Each emits only its granted
// fields: no content, no uploader identity, no client address.

// RecordSpent reports one spent output of an admitted overlay topic. It is
// nil-safe and does nothing while no side-car is granted overlay.spent.
func (r *Registry) RecordSpent(topic, txid string, vout uint32, spendingTxid string) {
	if r == nil {
		return
	}
	r.journal.Load().RecordSpent(topic, txid, vout, spendingTxid)
}

func (j *Journal) RecordSpent(topic, txid string, vout uint32, spendingTxid string) {
	if sub := j.subscription(overlaySpent); sub != nil {
		j.enqueue(sub, struct {
			Topic        string `json:"topic"`
			Txid         string `json:"txid"`
			Vout         uint32 `json:"vout"`
			SpendingTxid string `json:"spending_txid"`
		}{topic, txid, vout, spendingTxid})
	}
}

type storageEvent struct {
	Hash   string `json:"hash"`
	Size   int64  `json:"size"`
	Expiry int64  `json:"expiry"`
}

func (j *Journal) recordStorage(family eventFamily, hash string, size, expiry int64) {
	if sub := j.subscription(family); sub != nil {
		j.enqueue(sub, storageEvent{hash, size, expiry})
	}
}

// RecordStorageStored, RecordStorageRenewed and RecordStorageExpired report
// the host's committed, renewed and expired objects by content hash, size in
// bytes and expiry in Unix seconds.
func (j *Journal) RecordStorageStored(hash string, size, expiry int64) {
	j.recordStorage(storageStored, hash, size, expiry)
}

func (j *Journal) RecordStorageRenewed(hash string, size, expiry int64) {
	j.recordStorage(storageRenewed, hash, size, expiry)
}

func (j *Journal) RecordStorageExpired(hash string, size, expiry int64) {
	j.recordStorage(storageExpired, hash, size, expiry)
}
