package push

import (
	"testing"
	"time"
)

// A device that re-registers (pushsubscriptionchange, or a key rotation)
// while a wake-up is scheduled for the end of the window still gets that
// wake-up, at its new registration; the old endpoint gets nothing more.
func TestReregisteredDeviceGetsTheScheduledWakeUp(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	window := 300 * time.Millisecond
	h := newTestHub(t, s, window, "")
	if err := s.Put(testSub("one", "https://push.example.net/old")); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	svc.await(t, 1)
	// A second arrival inside the window schedules the trailing wake-up.
	h.MessageBoxArrival(testOwner, "inbox")
	time.Sleep(window / 4)
	if err := s.Put(testSub("one", "https://push.example.net/new")); err != nil {
		t.Fatal(err)
	}
	got := svc.await(t, 2)
	if got[1].url != "https://push.example.net/new" {
		t.Fatalf("trailing wake-up went to %s, want the new registration", got[1].url)
	}
	time.Sleep(window)
	for _, c := range svc.requests()[1:] {
		if c.url != "https://push.example.net/new" {
			t.Fatalf("a wake-up went to the old registration: %s", c.url)
		}
	}
	// The window still coalesces for the new registration.
	h.MessageBoxArrival(testOwner, "inbox")
	h.MessageBoxArrival(testOwner, "inbox")
	time.Sleep(window / 4)
	if n := len(svc.requests()); n != 3 {
		t.Fatalf("pushes after two arrivals in a fresh window = %d, want 3", n)
	}
}
