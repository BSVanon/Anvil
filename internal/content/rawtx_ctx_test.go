package content

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

type rawTxContextTransport func(*http.Request) (*http.Response, error)

func (f rawTxContextTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRawTxPassesContextToProviderPacingWait(t *testing.T) {
	raw := []byte{1, 2, 3, 4}
	txid := realTxid(raw)
	var calls atomic.Int64
	old := http.DefaultTransport
	http.DefaultTransport = rawTxContextTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(hex.EncodeToString(raw))),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	p, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: "http://woc.invalid"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.FetchRawTx(context.Background(), txid); err != nil {
		t.Fatal(err)
	}
	s := NewServer("", nil, nil, nil)
	s.SetProviders(p)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.RawTx(ctx, txid); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context deadline exceeded", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls=%d, want only the priming request", got)
	}
}
