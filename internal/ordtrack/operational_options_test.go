package ordtrack

import (
	"testing"
	"time"
)

func TestCredentialCachePolicy(t *testing.T) {
	c := newBeefCacheWithTTL(time.Second)
	c.put("id", nil, []byte("beef"), time.Now().Add(-2*time.Second))
	if _, raw := c.take("id", time.Now()); raw != nil {
		t.Fatal("expired configured cache entry was returned")
	}
}
