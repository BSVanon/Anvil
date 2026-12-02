package withheld

import (
	"reflect"
	"sort"
	"testing"
)

func TestSnapshotHasOnlyFixedAggregateKeys(t *testing.T) {
	got := make([]string, 0, len(Snapshot()))
	for name := range Snapshot() {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"acme", "envelope_pull", "envelope_push", "gasp_public", "messagebox", "pex", "ship", "tx_relay"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("counter keys = %v, want %v", got, want)
	}
}

func TestCountersAreProcessLifetimeAndMonotonic(t *testing.T) {
	before := Snapshot()["envelope_push"]
	Increment(EnvelopePush)
	Add(EnvelopePush, 2)
	if got := Snapshot()["envelope_push"]; got != before+3 {
		t.Fatalf("envelope_push = %d, want %d", got, before+3)
	}
}
