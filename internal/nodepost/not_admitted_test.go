package nodepost

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func notAdmittedRows(rows []doctor.Result) []doctor.Result {
	var found []doctor.Result
	for _, row := range rows {
		if row.Code == "advert_tracker_not_admitted" {
			found = append(found, row)
		}
	}
	return found
}

// A tracker that never admits the advert is dropped after the expiry and
// doctor then names its host, until a delivery to that host counts.
func TestNeverAdmittingTrackerIsDroppedAndDoctorNamesIt(t *testing.T) {
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	reserveMint(t, p, c)
	submitFixture(t, p, c)
	setProof(t, n, c, n.tip, true)
	processFixture(t, p)

	const expiry = 7 * 24 * time.Hour
	start := time.Now()
	refuse := true
	delivery := Delivery{
		Admit: func(context.Context, Entry, Candidate) error { return nil },
		Send: func(context.Context, Entry, Candidate, Tracker) error {
			if refuse {
				return fmt.Errorf("%w: tracker tracker.example: not_admitted", ErrNotAdmitted)
			}
			return nil
		},
	}
	baseline := p.Doctor(n.tip)
	// Inside the window the failure is retried as before and shows nothing.
	if err := p.RetryDelivery(t.Context(), start.Add(time.Hour), expiry, delivery); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("a refused delivery inside the window = %v, want it retried", err)
	}
	if got := p.Doctor(n.tip); !reflect.DeepEqual(got, baseline) || len(notAdmittedRows(got)) != 0 {
		t.Fatalf("doctor before the drop = %+v, want the unchanged %+v", got, baseline)
	}
	// Past the expiry the tracker is dropped and doctor names its host.
	if err := p.RetryDelivery(t.Context(), start.Add(expiry+time.Hour), expiry, delivery); err != nil {
		t.Fatal(err)
	}
	rows := notAdmittedRows(p.Doctor(n.tip))
	if len(rows) != 1 || rows[0].Status != doctor.StatusWarn || rows[0].Fields["tracker"] != "tracker.example" {
		t.Fatalf("doctor rows after the drop = %+v", rows)
	}
	// It is memory only: a restart clears it.
	if got := notAdmittedRows(Open(dir, 0, n.deps()).Doctor(n.tip)); len(got) != 0 {
		t.Fatalf("a restarted poster still reports %+v", got)
	}
	// A counted delivery to the host clears it.
	refuse = false
	c2 := signedFixture(t, 1, 2)
	intent := Intent{Names: []string{"tm_other"}, Topics: []string{"tm_ship"}, Reference: c2.Reference, Reserved: c2.Funding}
	if err := p.Reserve("tm_other", Mint, intent, []Tracker{{URL: "https://tracker.example", Topics: intent.Topics}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Submit(t.Context(), "tm_other", c2.Signed, c2.Reference, c2.Funding); err != nil || got != c2.TxID {
		t.Fatalf("submit %s: %v", got, err)
	}
	setProof(t, n, c2, n.tip, true)
	processFixture(t, p)
	if err := p.RetryDelivery(t.Context(), time.Now(), expiry, delivery); err != nil {
		t.Fatal(err)
	}
	if got := notAdmittedRows(p.Doctor(n.tip)); len(got) != 0 {
		t.Fatalf("a counted delivery left %+v", got)
	}
}

// An error that is not ErrNotAdmitted drops the tracker as before and adds no row.
func TestOtherDeliveryFailureDropsWithoutWarning(t *testing.T) {
	n, dir, c := newPostTest(), t.TempDir(), signedFixture(t, 1, 1)
	p := Open(dir, 0, n.deps())
	reserveMint(t, p, c)
	submitFixture(t, p, c)
	setProof(t, n, c, n.tip, true)
	processFixture(t, p)
	const expiry = 7 * 24 * time.Hour
	delivery := Delivery{
		Admit: func(context.Context, Entry, Candidate) error { return nil },
		Send:  func(context.Context, Entry, Candidate, Tracker) error { return errors.New("tracker unavailable") },
	}
	if err := p.RetryDelivery(t.Context(), time.Now().Add(expiry+time.Hour), expiry, delivery); err != nil {
		t.Fatal(err)
	}
	if got := notAdmittedRows(p.Doctor(n.tip)); len(got) != 0 {
		t.Fatalf("a plain failure produced %+v", got)
	}
}
