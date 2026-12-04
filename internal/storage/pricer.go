package storage

// Pricer prices storage: the satoshis for keeping sizeBytes for
// retentionMinutes. POST /quote answers what it says.
type Pricer interface {
	Price(sizeBytes, retentionMinutes int64) (int64, error)
}

// ZeroPricer prices every file at 0 satoshis.
type ZeroPricer struct{}

// Price answers 0.
func (ZeroPricer) Price(int64, int64) (int64, error) { return 0, nil }
