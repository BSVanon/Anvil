package headers

import "testing"

// The genesis header's timestamp is the tip time of a fresh store.
func TestTipTimeReadsTheTipHeaderTimestamp(t *testing.T) {
	s := tmpStore(t)
	got, err := s.TipTime()
	if err != nil {
		t.Fatal(err)
	}
	if got.Unix() != 1231006505 {
		t.Fatalf("tip time = %d, want the genesis timestamp 1231006505", got.Unix())
	}
}
