package api

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBH1Cycle2NewOwnerClientCacheIsBoundedAndExpiresIdle(t *testing.T) {
	const cacheLimit = 1024
	allowance := newBackupHomeOwnerAllowance(20, false, 1)
	now := time.Now()
	allowance.now = func() time.Time { return now }
	for i := 0; i < cacheLimit+80; i++ {
		request := httptest.NewRequest("POST", "http://node.test/messages/home", nil)
		request.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:1234", i/65536, (i/256)%256, i%256)
		if _, reserved, retry := allowance.reserve(request, fmt.Sprintf("owner-%d", i)); !reserved || retry != 0 {
			t.Fatalf("client %d reserve = %t, retry=%v", i, reserved, retry)
		}
	}
	if got := len(allowance.clients); got > cacheLimit {
		t.Fatalf("client cache size = %d, cap %d", got, cacheLimit)
	}
	now = now.Add(2 * backupHomeOwnerWindow)
	fresh := httptest.NewRequest("POST", "http://node.test/messages/home", nil)
	fresh.RemoteAddr = "192.0.2.1:1234"
	if _, reserved, _ := allowance.reserve(fresh, "fresh-owner"); !reserved {
		t.Fatal("fresh client was not admitted after idle expiry")
	}
	if got := len(allowance.clients); got != 1 {
		t.Fatalf("idle clients retained = %d, want only fresh client", got)
	}
}
