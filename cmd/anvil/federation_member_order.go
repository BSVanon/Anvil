package main

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

var errMemberCursorNotAdvancing = errors.New("member sync page cursor did not move strictly forward")

// laterThan reports whether c is strictly after other in the serving node's
// listing order. That order is the storage key's: the score (numeric, for the
// non-negative finite scores the node stores), then the txid as its display
// string, then the output index as a decimal string, each compared bytewise
// (storage topicIndexKey). A cursor with no outpoint sorts before every entry
// at its score, since a listing from it includes that score's first entry.
func (c memberSyncCursor) laterThan(other memberSyncCursor) bool {
	if math.IsNaN(c.Score) || math.IsInf(c.Score, 0) || c.Score < 0 {
		return false
	}
	if c.Score != other.Score {
		return c.Score > other.Score
	}
	if c.After == nil {
		return false
	}
	if other.After == nil {
		return true
	}
	if byTxid := strings.Compare(c.After.Txid.String(), other.After.Txid.String()); byTxid != 0 {
		return byTxid > 0
	}
	return strings.Compare(strconv.FormatUint(uint64(c.After.Index), 10), strconv.FormatUint(uint64(other.After.Index), 10)) > 0
}
