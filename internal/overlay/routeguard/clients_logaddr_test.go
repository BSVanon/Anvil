package routeguard

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/logaddr"
)

// warnArgs runs one request from a loopback address (which triggers the
// "shared address" warning) and returns that warning's key/value arguments.
func warnArgs(t *testing.T) []any {
	t.Helper()
	var got []any
	s := newClientSet(1<<20, 1, 1)
	s.warn = func(_ string, args ...any) { got = args }
	s.keyOf(requestFrom("127.0.0.1", 1))
	if got == nil {
		t.Fatal("no warning fired")
	}
	return got
}

func TestWarningsCarryNoAddressByDefault(t *testing.T) {
	logaddr.SetMode(logaddr.Off)
	for _, a := range warnArgs(t) {
		if s, ok := a.(string); ok && (s == "address" || s == "127.0.0.1") {
			t.Fatalf("default setting logged the client address: %v", a)
		}
	}
}

func TestWarningsAddressFollowsSetting(t *testing.T) {
	t.Cleanup(func() { logaddr.SetMode(logaddr.Off) })
	logaddr.SetMode(logaddr.Prefix)
	args := warnArgs(t)
	if args[0] != "address" || args[1] != "127.0.0.0/24" {
		t.Fatalf("prefix mode args = %v", args)
	}
}
