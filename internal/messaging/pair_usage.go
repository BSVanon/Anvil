package messaging

import "strings"

// PairUsage returns how many messages, and how many body bytes, sender holds
// in recipient's boxes on this node: the same counter the per-pair quota
// reads. A capability-box queue uses it to enforce its own per-box limits.
func (s *Store) PairUsage(sender, recipient string) (messages, bytes int64, err error) {
	value, err := readCounter(s.db, pairCounterKey(strings.ToLower(sender), strings.ToLower(recipient)))
	if err != nil {
		return 0, 0, err
	}
	return value.Count, value.Bytes, nil
}
