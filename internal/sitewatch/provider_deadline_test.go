package sitewatch

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
)

type hangingWatchProvider struct {
	hex      string
	calls    atomic.Int32
	canceled chan error
}

func (p *hangingWatchProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	if p.calls.Add(1) == 1 {
		<-req.Context().Done()
		err := req.Context().Err()
		p.canceled <- err
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(p.hex))}, nil
}

type pinnedWatchTxSource chan struct{}

func (p pinnedWatchTxSource) FetchRawTx(string) (string, error) {
	<-p
	return "", content.ErrNoVersion
}

func TestWatchProviderDeadlineReleasesExpectedSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, false)
		wallet := ordtracktest.NewWallet(t)
		tx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/plain", []byte("healthy"))})
		txid := tx.TxID().String()
		outpoint := txid + "_0"
		provider := &hangingWatchProvider{hex: tx.Hex(), canceled: make(chan error, 1)}
		netguard.SetRoundTripperForTest(t, provider)
		p2p := make(pinnedWatchTxSource)
		defer close(p2p)
		server := content.NewServer("https://provider.example", p2p, nil, nil)
		r := NewRunner(f.open(), RunnerConfig{Interval: time.Second,
			Resolve: func(context.Context, string, int) (content.VersionLocation, error) {
				return content.VersionLocation{Outpoint: outpoint, ContentOutpoint: outpoint}, nil
			},
			ReadContent: func(ctx context.Context, _ string) ([]byte, string, error) {
				return server.InscriptionWithin(ctx, txid, 0, int64(len(tx.Bytes())))
			},
		})
		site := r.expected.sites[siteA]
		r.Pass(t.Context())
		synctest.Wait()
		select {
		case err := <-provider.canceled:
			if err != context.DeadlineExceeded {
				t.Fatalf("provider context = %v, want deadline exceeded", err)
			}
		default:
			t.Fatal("first pass never reached the HTTP provider's deadline")
		}
		if got := site.value.Load().config.value; got != "not_observed" {
			t.Fatalf("timed-out content verdict = %s, want not_observed", got)
		}
		waitForWatchSlot(t, site.slot)
		r.Pass(t.Context())
		if got, calls := site.value.Load().config.value, provider.calls.Load(); got != "none" || calls != 2 {
			t.Fatalf("second pass verdict = %s after %d provider calls, want none after 2", got, calls)
		}
	})
}
