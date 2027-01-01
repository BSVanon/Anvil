package handles

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAnchorAgeOnDelayedWaiter(t *testing.T) {
	for _, tc := range []struct {
		name         string
		elapsed      time.Duration
		maxAge       time.Duration
		rotateFirst  bool
		rotationAge  time.Duration
		wantRotation bool
	}{
		{name: "newer epoch accepted", elapsed: 31 * time.Second, rotateFirst: true, wantRotation: true},
		{name: "within age", elapsed: 29 * time.Second},
		{name: "superseded within age", elapsed: 10 * time.Second, rotateFirst: true, rotationAge: 5 * time.Second, wantRotation: true},
		{name: "past caller age", elapsed: 6 * time.Second, maxAge: 5 * time.Second, wantRotation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cacheAge = 30 * time.Second
			start := time.Unix(120, 0)
			now := start
			started, release := make(chan struct{}), make(chan struct{})
			releaseFetch := sync.OnceFunc(func() { close(release) })
			defer releaseFetch()
			var hits atomic.Int32
			reader := anchorReader(t, AnchorOptions{CacheAge: cacheAge, Now: func() time.Time { return now },
				Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
					key := rotatedCertifierHex
					if hits.Add(1) == 1 {
						key = exampleCertifierHex
						close(started)
						<-release
					}
					return manifestResponse(r, http.StatusOK, manifestWith(key, handlesV1)), nil
				})})
			domain, err := ParseDomain(testDomain)
			require.NoError(t, err)
			first, delayed := make(chan anchorResult, 1), make(chan anchorResult, 1)
			go func() {
				a, out := reader.Lookup(t.Context(), domain, 0)
				first <- anchorResult{anchor: a, outcome: out}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("first fetch did not start")
			}

			resume := make(chan struct{})
			waiter := &waitingContext{Context: t.Context(), wait: make(chan struct{}), resume: resume}
			resumeWaiter := sync.OnceFunc(func() { close(resume) })
			defer resumeWaiter()
			go func() {
				a, out := reader.Lookup(waiter, domain, tc.maxAge)
				delayed <- anchorResult{anchor: a, outcome: out}
			}()
			select {
			case <-waiter.wait:
			case <-time.After(5 * time.Second):
				t.Fatal("waiter did not join the first fetch")
			}
			releaseFetch()
			firstResult := <-first
			require.Equal(t, AnchorOK, firstResult.outcome)
			require.EqualValues(t, 1, firstResult.anchor.Epoch)
			require.Equal(t, start, firstResult.anchor.FetchedAt)

			now = start.Add(tc.elapsed)
			if tc.rotateFirst {
				a, out := reader.Lookup(t.Context(), domain, tc.rotationAge)
				require.Equal(t, AnchorOK, out)
				require.EqualValues(t, 2, a.Epoch)
				require.Equal(t, rotatedCertifierHex, a.CertifierKey)
			}
			resumeWaiter()
			got := <-delayed
			require.Equal(t, AnchorOK, got.outcome)
			if tc.wantRotation {
				require.EqualValues(t, 2, got.anchor.Epoch,
					"waiter received epoch %d with age %s", got.anchor.Epoch, now.Sub(got.anchor.FetchedAt))
				require.Equal(t, rotatedCertifierHex, got.anchor.CertifierKey)
				require.Equal(t, now, got.anchor.FetchedAt)
				require.EqualValues(t, 2, hits.Load())
			} else {
				require.Equal(t, firstResult, got)
				require.EqualValues(t, 1, hits.Load())
			}
		})
	}
}
