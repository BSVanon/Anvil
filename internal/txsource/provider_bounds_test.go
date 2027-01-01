package txsource

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countedResponseBody struct {
	reader      io.Reader
	read        int
	readAtClose int
	closed      bool
}

func (b *countedResponseBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += n
	return n, err
}

func (b *countedResponseBody) Close() error {
	b.readAtClose = b.read
	b.closed = true
	return nil
}

func TestBoundedRawFetchStopsEncodedResponseBeforeDecode(t *testing.T) {
	const maxRaw int64 = 64
	body := &countedResponseBody{reader: strings.NewReader(strings.Repeat("00", int(maxRaw)+100))}
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
	})
	providerClient := newClient(endpoints[WhatsOnChain], "https://index.example/v1/bsv/main", "", newBurstGate(10000, 10, 0, time.Minute, time.Hour), &http.Client{Transport: transport})
	providers := &Providers{clients: []*client{providerClient}}
	_, _, err := providers.FetchRawTxBounded(t.Context(), strings.Repeat("0", 64), maxRaw)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("error=%v, want response-too-large", err)
	}
	if body.read > int(maxRaw*2+3) || !body.closed {
		t.Fatalf("read=%d closed=%t, want at most %d bytes and closed", body.read, body.closed, maxRaw*2+3)
	}
}

func TestBoundedRawFetchDrainsProviderMissBeforeClose(t *testing.T) {
	const missBody = "miss"
	for _, bounded := range []bool{true, false} {
		body := &countedResponseBody{reader: strings.NewReader(missBody)}
		providers := rawWaitProviders(t, []string{WhatsOnChain}, rawWaitTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: body}, nil
		}))
		txid := strings.Repeat("0", 64)
		var err error
		if bounded {
			_, _, err = providers.FetchRawTxBounded(t.Context(), txid, 64)
		} else {
			_, _, err = providers.FetchRawTx(t.Context(), txid)
		}
		if !errors.Is(err, ErrMiss) || !body.closed || body.readAtClose != len(missBody) {
			t.Errorf("bounded=%t: error=%v closed=%t bytes read before close=%d, want a miss and all %d bytes read before close",
				bounded, err, body.closed, body.readAtClose, len(missBody))
		}
	}
}

func TestOrdinaryRawFetchRetainsSharedLimit(t *testing.T) {
	raw := make([]byte, (128<<10)+1)
	body := hex.EncodeToString(raw)
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	providerClient := newClient(endpoints[WhatsOnChain], "https://index.example/v1/bsv/main", "", newBurstGate(10000, 10, 0, time.Minute, time.Hour), &http.Client{Transport: transport})
	got, _, err := (&Providers{clients: []*client{providerClient}}).FetchRawTx(t.Context(), realTxid(raw))
	if err != nil || len(got) != len(raw) {
		t.Fatalf("bytes=%d err=%v", len(got), err)
	}
}

func TestProviderHTTPClientCapsRedirects(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		http.Redirect(w, r, fmt.Sprintf("/next-%d", n), http.StatusFound)
	}))
	defer server.Close()

	client := server.Client()
	client.Timeout = 2 * time.Second
	client.CheckRedirect = providerHTTPClientWithTimeout(client.Timeout).CheckRedirect
	response, err := client.Get(server.URL)
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("unbounded redirect chain succeeded")
	}
	if got := requests.Load(); got != 10 {
		t.Fatalf("requests=%d, want redirect cap at 10", got)
	}
}
