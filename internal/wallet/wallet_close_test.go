package wallet

import (
	"runtime"
	"strings"
	"testing"
)

// toolboxBroadcasterGoroutines counts goroutines running inside the toolbox
// storage provider's background broadcaster.
func toolboxBroadcasterGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "(*BackgroundBroadcaster)") {
			count++
		}
	}
	return count
}

// Close must stop the provider's background broadcaster and wait for it, so
// nothing writes to the wallet database after the node or a test's
// temporary directory is gone.
func TestCloseWaitsForToolboxBackgroundBroadcaster(t *testing.T) {
	before := toolboxBroadcasterGoroutines()
	nw, _ := newStorageBroadcastWallet(t)
	if running := toolboxBroadcasterGoroutines(); running <= before {
		t.Fatalf("broadcaster goroutines = %d, want more than %d while the wallet is open", running, before)
	}
	fundStorageWallet(t, nw)
	sendFromStorageWallet(t, nw)
	nw.Close()
	if after := toolboxBroadcasterGoroutines(); after > before {
		t.Fatalf("broadcaster goroutines after Close = %d, want at most %d", after, before)
	}
}
