package push

import "testing"

// The operator's list is a snapshot: removing from it must not delete a device
// the owner registered again since.
func TestDeleteSeenSparesADeviceRegisteredAgainSinceTheList(t *testing.T) {
	s := openTestStore(t, Limits{})
	if err := s.Put(testSub("phone", "https://push.example.net/one")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(testSub("tablet", "https://push.example.net/two")); err != nil {
		t.Fatal(err)
	}
	seen := s.AdminList()
	if len(seen) != 2 {
		t.Fatalf("list = %v", seen)
	}
	if err := s.Put(testSub("phone", "https://push.example.net/three")); err != nil {
		t.Fatal(err)
	}
	for _, device := range seen {
		gone, err := s.DeleteSeen(device)
		if err != nil {
			t.Fatal(err)
		}
		if want := device.DeviceID == "tablet"; gone != want {
			t.Errorf("DeleteSeen(%s) = %v, want %v", device.DeviceID, gone, want)
		}
	}
	if left := s.AdminList(); len(left) != 1 || left[0].DeviceID != "phone" {
		t.Fatalf("after the removals: %v", left)
	}
	// A view built by hand names no stored subscription and removes by name.
	if gone, err := s.DeleteSeen(AdminDevice{Owner: testOwner, Device: Device{DeviceID: "phone"}}); err != nil || !gone {
		t.Fatalf("DeleteSeen by name = %v, %v", gone, err)
	}
}
