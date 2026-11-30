package gossip

import (
	"errors"
	"testing"
)

type unexpectedControl struct{}

func (unexpectedControl) encodeControl() ([]byte, error) { return []byte("application bytes"), nil }

func TestSendControlRejectsUnexpectedImplementation(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	if err := manager.sendControl(nil, nil, unexpectedControl{}); !errors.Is(err, errUnknownControlFrame) {
		t.Fatalf("sendControl error = %v, want %v", err, errUnknownControlFrame)
	}
}
