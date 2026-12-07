package envelope

import (
	"errors"
	"fmt"
)

// ErrStoreFault marks an ingest refusal caused by this node's own storage (a
// disk read or write error, a pin that cannot be read or decoded), never by the
// envelope. Nothing was stored; the same envelope may be sent again once the
// store recovers. Validation refusals (signature, size, dating, duplicate and
// so on) never match it.
var ErrStoreFault = errors.New("envelope store fault")

// ErrRulePinUnavailable is returned when a topic's rule pin could not be read,
// decoded or written. It is a store fault.
var ErrRulePinUnavailable = fmt.Errorf("topic rule pin unavailable: %w", ErrStoreFault)

// storeFault wraps a LevelDB error from an ingest path as a store fault.
func storeFault(op string, err error) error {
	return fmt.Errorf("%w: %s: %v", ErrStoreFault, op, err)
}

// testDurablePinStep is a test seam: called inside the durable rule-pin block
// of writeDurableLocked with "read" (before the pin read) and "write" (after
// the pin was computed, before the batch). Nil in production.
var testDurablePinStep func(stage string)

// testPinCountIterErr and testOriginReadErr are test seams: an error they
// return stands in for a LevelDB read fault in the expiring-pin count scan and
// the durable origin side-record read. Nil in production.
var (
	testPinCountIterErr func() error
	testOriginReadErr   func() error
)

// SetPinCountFaultForTest makes the expiring-pin count scan fail with err until
// it is called again with nil. Tests only.
func SetPinCountFaultForTest(err error) {
	if err == nil {
		testPinCountIterErr = nil
		return
	}
	testPinCountIterErr = func() error { return err }
}

// DamageRulePinForTest overwrites a topic's stored pin with a value that cannot be
// decoded. Tests only.
func (s *Store) DamageRulePinForTest(topic string) error {
	return s.db.Put(rulePinKey(topic), []byte("{not json"), nil)
}
