package doctor

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

func sidecarStateFields(t *testing.T, held sidecar.HeldEnvelopeTopics) map[string]any {
	t.Helper()
	report := Collect(context.Background(), Inputs{SidecarStateCode: sidecar.StateDamaged, SidecarHeld: held})
	for _, result := range report.Results {
		if result.ID == SidecarStateID {
			return result.Fields
		}
	}
	t.Fatal("no side-car state result")
	return nil
}

// Doctor names the envelope topics held while side-car state is
// unavailable, listing safe names and counting all of them.
func TestSidecarStateResultNamesPausedEnvelopeTopics(t *testing.T) {
	fields := sidecarStateFields(t, sidecar.HeldEnvelopeTopics{Topics: []string{"app:events", "not a label/x"}})
	named, _ := fields["unavailable_bindings"].([]string)
	if len(named) != 1 || named[0] != "app:events" || fields["unavailable_binding_count"] != 2 {
		t.Fatalf("state result fields = %#v", fields)
	}
	if _, present := fields["all_data_topics_held"]; present {
		t.Fatalf("named topics alone hold no other topic: %#v", fields)
	}
}

// Item 4: doctor says when every data topic is held.
func TestSidecarStateResultReportsEveryDataTopicHeld(t *testing.T) {
	fields := sidecarStateFields(t, sidecar.HeldEnvelopeTopics{All: true})
	if fields["all_data_topics_held"] != true || fields["reason"] != sidecar.StateDamaged {
		t.Fatalf("state result fields = %#v", fields)
	}
}
