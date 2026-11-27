package txsource

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type observedBody struct {
	reader *strings.Reader
	read   int
	closed bool
}

func newObservedBody(s string) *observedBody { return &observedBody{reader: strings.NewReader(s)} }

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += n
	return n, err
}

func (b *observedBody) Close() error {
	b.closed = true
	return nil
}

func TestProviderResponseBodyDrainedAndClosedOnHTTPError(t *testing.T) {
	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := newObservedBody("upstream error detail")
	p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: body, Request: req}, nil
	})
	_, _, _ = p.FetchRawTx(context.Background(), strings.Repeat("ab", 32))
	if !body.closed || body.read != len("upstream error detail") {
		t.Fatalf("body closed=%v read=%d, want closed and %d bytes drained", body.closed, body.read, len("upstream error detail"))
	}
}

func TestDrainAndCloseLimitsReadBeforeClosing(t *testing.T) {
	body := newObservedBody(strings.Repeat("x", 64<<10+1))
	drainAndClose(body)
	if !body.closed || body.read != 64<<10 {
		t.Fatalf("body closed=%v read=%d, want closed and %d bytes drained", body.closed, body.read, 64<<10)
	}
}

func TestProofSpentAndHeightBodiesDrainOnHTTPError(t *testing.T) {
	for _, kind := range []string{"proof", "spent", "height"} {
		t.Run(kind, func(t *testing.T) {
			name := BananaBlocks
			if kind == "height" {
				name = WhatsOnChain
			}
			p, err := NewProviders([]string{name}, URLOverrides{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			body := newObservedBody("upstream error detail")
			client := p.clients[0]
			if kind == "height" {
				client = p.woc
			}
			client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: body, Request: req}, nil
			})
			switch kind {
			case "proof":
				_, _ = p.FetchProof(context.Background(), fixtureTxid)
			case "spent":
				_, _, _, _ = p.SpentStatus(context.Background(), BananaBlocks, fixtureTxid, 0)
			case "height":
				_, _ = p.FetchWhatsOnChainTxInfo(context.Background(), fixtureTxid, "")
			}
			if !body.closed || body.read != len("upstream error detail") {
				t.Fatalf("body closed=%v read=%d, want closed and fully drained", body.closed, body.read)
			}
		})
	}
}

func TestProviderProofRequestCarriesContext(t *testing.T) {
	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = p.FetchProof(ctx, fixtureTxid)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FetchProof error = %v, want context deadline", err)
	}
}

func TestProviderProofRequestCarriesDeadline(t *testing.T) {
	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) > 2*time.Second {
			return nil, errors.New("request does not carry the caller's short deadline")
		}
		body := part2Proof(fixtureTxid, 0, `"`+strings.Repeat("02", 32)+`"`)
		return part2Response(req, http.StatusOK, body), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.FetchProof(ctx, fixtureTxid); err != nil {
		t.Fatalf("FetchProof did not pass the caller's deadline: %v", err)
	}
}

func TestProviderRedirectPolicy(t *testing.T) {
	raw := []byte{9, 8, 7, 6}
	txid := realTxid(raw)

	t.Run("same host allowed", func(t *testing.T) {
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.Path != "/final" {
				resp := part2Response(req, http.StatusFound, "redirect")
				resp.Header.Set("Location", "/final")
				return resp, nil
			}
			return part2Response(req, http.StatusOK, fmtHex(raw)), nil
		})
		got, _, err := p.FetchRawTx(context.Background(), txid)
		if err != nil || string(got) != string(raw) || calls != 2 {
			t.Fatalf("same-host redirect: got=%x calls=%d err=%v", got, calls, err)
		}
	})

	t.Run("cross host refused", func(t *testing.T) {
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.Host == "127.0.0.1" {
				return part2Response(req, http.StatusOK, fmtHex(raw)), nil
			}
			resp := part2Response(req, http.StatusFound, "redirect")
			resp.Header.Set("Location", "http://127.0.0.1/private")
			return resp, nil
		})
		if _, _, err := p.FetchRawTx(context.Background(), txid); !errors.Is(err, ErrMiss) {
			t.Fatalf("cross-host redirect error = %v, want miss", err)
		}
		if calls != 1 {
			t.Fatalf("transport called %d times, want no request to the redirect host", calls)
		}
	})
}

func fmtHex(raw []byte) string {
	const digits = "0123456789abcdef"
	b := make([]byte, len(raw)*2)
	for i, v := range raw {
		b[2*i], b[2*i+1] = digits[v>>4], digits[v&15]
	}
	return string(b)
}

var _ io.ReadCloser = (*observedBody)(nil)
