//go:build !linux && !darwin

package updatepolicy

import (
	"errors"
	"testing"
	"time"
)

func TestFileOperationsFailClosedOnThisSystem(t *testing.T) {
	now := time.Now()
	scope := SystemRootScope
	_, _, readErr := scope.ReadDesired("/data", 1, now)
	_, updateErr := UpdateDesired("/data", nil, nil, now)
	_, _, observedErr := scope.ReadObserved("/run/observed.json")
	_, recordErr := scope.ReadUnitRecord("/data", 1)
	_, statErr := StatUnitFile("/etc/systemd/system/anvil-a.service")
	for name, err := range map[string]error{
		"ReadDesired":     readErr,
		"WriteDesired":    scope.WriteDesired("/data", Desired{}, 1, 1, now),
		"UpdateDesired":   updateErr,
		"ReadObserved":    observedErr,
		"WriteObserved":   scope.WriteObserved("/run/observed.json", Observed{Outcome: "disabled"}),
		"WriteRootFile":   scope.WriteRootFile("/run/state.json", nil, 0644),
		"WriteUnitRecord": scope.WriteUnitRecord("/data", 1, UnitRecord{}),
		"ReadUnitRecord":  recordErr,
		"StatUnitFile":    statErr,
	} {
		if !errors.Is(err, ErrUnsupportedSystem) {
			t.Errorf("%s err=%v", name, err)
		}
	}
}
