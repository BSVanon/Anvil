package wallet

import (
	"context"
	"errors"
	"reflect"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// StatusOverride lets the wallet repair answer GetStatusForTxIDs from the
// verdict evidence it gathered this cycle, before any upstream probe.
//
// Only three answers are accepted: "mined" with a depth of at least 1,
// "known" with no depth or depth 0, and "unknown" with no depth. Any other
// answer fails the whole call: it never falls through to the probe and never
// reads as "known". The toolbox's double-spend re-check counts every status
// but "unknown" as known to the network and promotes the tx on it.
type StatusOverride interface {
	// StatusFor is called with the lowercase display-order txid hex. It returns
	// the detail to answer and true when the repair holds a current verdict for
	// that txid; otherwise false, and the normal probe runs.
	StatusFor(txid string) (wdk.TxStatusDetail, bool)
}

type statusOverrideSlot struct{ override StatusOverride }

var (
	errOverrideShape = errors.New("the status override answered outside mined (depth >= 1), known (depth 0) and unknown (no depth)")
	errOverridePanic = errors.New("the status override failed unexpectedly")
)

// SetStatusOverride sets the status override GetStatusForTxIDs consults
// first. nil, or a nil pointer, map, slice, func or chan of a type that
// implements StatusOverride, removes it. It is atomic and safe to call while
// the wallet's background tasks run.
func (s *AnvilServices) SetStatusOverride(o StatusOverride) {
	if s == nil {
		return
	}
	if nilOverride(o) {
		s.statusOverride.Store(nil)
		return
	}
	s.statusOverride.Store(&statusOverrideSlot{override: o})
}

// SetStatusOverride sets the status override on the wallet's services.
func (nw *NodeWallet) SetStatusOverride(o StatusOverride) {
	if nw == nil || nw.services == nil {
		return
	}
	nw.services.SetStatusOverride(o)
}

func nilOverride(o StatusOverride) bool {
	if o == nil {
		return true
	}
	v := reflect.ValueOf(o)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	}
	return false
}

// overrideAnswer is the override's verdict for a validated lowercase txid,
// with TxID set to the key. It is consulted before the stored proof and any
// probe: the override is the repair's own evidence and answers first. A
// "mined" verdict is still refused when this node holds a proof for the txid
// that fails the check against local headers, so the two never disagree
// silently: that txid alone answers as a bad stored proof does ("known", no
// depth). An answer outside the accepted shapes, or a panic in the override,
// is an error.
func (s *AnvilServices) overrideAnswer(ctx context.Context, hash *chainhash.Hash, key string) (wdk.TxStatusDetail, bool, error) {
	detail, ok, err := s.overrideStatus(key)
	if err != nil || !ok {
		return wdk.TxStatusDetail{}, false, err
	}
	if detail.Status == wdk.ResultStatusForTxIDMined.String() {
		if _, err := s.storedPath(ctx, hash, key); err != nil {
			return badStoredProofAnswer(key), true, nil
		}
	}
	return detail, true, nil
}

func (s *AnvilServices) overrideStatus(key string) (detail wdk.TxStatusDetail, ok bool, err error) {
	slot := s.statusOverride.Load()
	if slot == nil {
		return wdk.TxStatusDetail{}, false, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			detail, ok, err = wdk.TxStatusDetail{}, false, errOverridePanic
		}
	}()
	detail, ok = slot.override.StatusFor(key)
	if !ok {
		return wdk.TxStatusDetail{}, false, nil
	}
	if !overrideShapeAccepted(detail) {
		return wdk.TxStatusDetail{}, false, errOverrideShape
	}
	answer := wdk.TxStatusDetail{TxID: key, Status: detail.Status}
	if detail.Depth != nil {
		depth := *detail.Depth // the override's own value is never shared
		answer.Depth = &depth
	}
	return answer, true, nil
}

func overrideShapeAccepted(detail wdk.TxStatusDetail) bool {
	switch detail.Status {
	case wdk.ResultStatusForTxIDMined.String():
		return detail.Depth != nil && *detail.Depth >= 1
	case wdk.ResultStatusForTxIDKnown.String():
		return detail.Depth == nil || *detail.Depth == 0
	case wdk.ResultStatusForTxIDNotFound.String():
		return detail.Depth == nil
	}
	return false
}
