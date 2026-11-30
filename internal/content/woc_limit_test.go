package content

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

const testWoCTxid = "3f655413e56f0a353da881ea08de93bb735f279228f201d6804d4d17767cba44"

// realTxid returns the double-SHA256, byte-reversed hash of raw — the same
// value verifyTxidMatch computes — so tests can build a body and the txid
// that genuinely matches it, instead of an arbitrary placeholder.
func realTxid(raw []byte) string {
	return chainhash.DoubleHashH(raw).String()
}

// newWoCStub serves hexBody (or 404 when hexBody is nil) on /tx/{txid}/hex
// and returns a Server pointed at it.
func newWoCStub(t *testing.T, hexBody, _ []byte) *Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tx/{txid}/hex", func(w http.ResponseWriter, r *http.Request) {
		if hexBody == nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(hexBody)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return NewServer(srv.URL, nil, nil, nil)
}

type cancelingWoCBody struct{ cancel context.CancelFunc }

func (b cancelingWoCBody) Read([]byte) (int, error) {
	b.cancel()
	return 0, errors.New("read interrupted")
}

func (cancelingWoCBody) Close() error { return nil }

// assertTooLarge fails unless err is the WoC size-cap error.
func assertTooLarge(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the WoC size cap to reject the reply, got nil")
	}
	if !errors.Is(err, errWoCResponseTooLarge) || !strings.Contains(err.Error(), "WoC response exceeds size cap") {
		t.Fatalf("expected %q, got: %v", errWoCResponseTooLarge, err)
	}
}

// TestFetchRawTxFromWoC_HexPathCapped: a /hex reply one byte over
// maxWoCTxHexBytes must be refused instead of read into memory whole.
func TestFetchRawTxFromWoC_HexPathCapped(t *testing.T) {
	s := newWoCStub(t, bytes.Repeat([]byte("a"), maxWoCTxHexBytes+1), nil)
	_, err := s.fetchRawTxFromWoC(context.Background(), testWoCTxid)
	assertTooLarge(t, err)
}

// TestFetchRawTxFromWoC_NonOKReportsHexReply confirms the raw endpoint is
// the only request and that an error identifies the reply actually received.
func TestFetchRawTxFromWoC_NonOKReportsHexReply(t *testing.T) {
	var paths []string
	s := NewServer("http://woc.invalid", nil, nil, nil)
	s.client = &http.Client{Transport: rawTxContextTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		return &http.Response{
			StatusCode: http.StatusTeapot,
			Status:     "418 I'm a teapot",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})}

	_, err := s.fetchRawTxFromWoC(context.Background(), testWoCTxid)
	if err == nil || !strings.Contains(err.Error(), "418 I'm a teapot") || !strings.Contains(err.Error(), "/hex") {
		t.Fatalf("expected error naming the /hex 418 reply, got %v", err)
	}
	wantPath := "/tx/" + testWoCTxid + "/hex"
	if len(paths) != 1 || paths[0] != wantPath {
		t.Fatalf("requests = %v, want only %q", paths, wantPath)
	}
}

// TestFetchRawTxFromWoC_AtCapAccepted: a reply of exactly maxWoCTxHexBytes is
// still served, so the cap only refuses what is over it. The body must also
// be the real preimage of the requested txid, now that fetchRawTxFromWoC
// verifies every reply.
func TestFetchRawTxFromWoC_AtCapAccepted(t *testing.T) {
	raw := bytes.Repeat([]byte{0xaa}, maxWoCTxHexBytes/2)
	hexBody := []byte(hex.EncodeToString(raw))
	if len(hexBody) != maxWoCTxHexBytes {
		t.Fatalf("test setup: hex body is %d bytes, want %d", len(hexBody), maxWoCTxHexBytes)
	}
	txid := realTxid(raw)

	s := newWoCStub(t, hexBody, nil)
	got, err := s.fetchRawTxFromWoC(context.Background(), txid)
	if err != nil {
		t.Fatalf("a reply at the cap, matching the requested txid, must be accepted, got: %v", err)
	}
	if len(got) != maxWoCTxHexBytes {
		t.Fatalf("expected %d hex chars, got %d", maxWoCTxHexBytes, len(got))
	}
}

// TestFetchRawTxFromWoC_SmallHexReplyUnchanged confirms the raw endpoint's
// ordinary, trimmed reply is served unchanged.
func TestFetchRawTxFromWoC_SmallHexReplyUnchanged(t *testing.T) {
	hexRaw := []byte{0x01, 0x00, 0xbe, 0xef}
	got, err := newWoCStub(t, []byte(" 0100beef\n"), nil).fetchRawTxFromWoC(context.Background(), realTxid(hexRaw))
	if err != nil || got != "0100beef" {
		t.Fatalf("hex path: got %q, %v; want \"0100beef\"", got, err)
	}
}

// TestFetchRawTxFromWoC_RawHexMismatchRejected: a fake WhatsOnChain that
// returns a different tx's bytes must never have those bytes served.
func TestFetchRawTxFromWoC_RawHexMismatchRejected(t *testing.T) {
	wrongRaw := []byte{0xde, 0xad, 0xbe, 0xef}
	requestedTxid := realTxid([]byte{0x00, 0x01, 0x02, 0x03}) // a different, real txid

	s := newWoCStub(t, []byte(hex.EncodeToString(wrongRaw)), nil)
	got, err := s.fetchRawTxFromWoC(context.Background(), requestedTxid)
	if got != "" {
		t.Fatalf("mismatched bytes must never be returned, got %q", got)
	}
	if !errors.Is(err, errTxidMismatch) {
		t.Fatalf("expected errTxidMismatch, got: %v", err)
	}
}

// TestFetchRawTxFromWoC_HexMismatchDoesNotRequestJSON confirms a mismatched
// raw reply is final for this source and cannot trigger a JSON request.
func TestFetchRawTxFromWoC_HexMismatchDoesNotRequestJSON(t *testing.T) {
	wrongRaw := []byte{0xde, 0xad, 0xbe, 0xef}
	var paths []string
	s := NewServer("http://woc.invalid", nil, nil, nil)
	s.client = &http.Client{Transport: rawTxContextTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(hex.EncodeToString(wrongRaw))),
		}, nil
	})}

	txid := realTxid([]byte{0x02, 0x00, 0xbe, 0xef})
	_, err := s.fetchRawTxFromWoC(context.Background(), txid)
	if !errors.Is(err, errTxidMismatch) {
		t.Fatalf("expected errTxidMismatch, got %v", err)
	}
	wantPath := "/tx/" + txid + "/hex"
	if len(paths) != 1 || paths[0] != wantPath {
		t.Fatalf("requests = %v, want only %q", paths, wantPath)
	}
}

func TestFetchRawTxFromWoC_CanceledContextSkipsRequest(t *testing.T) {
	var calls int
	s := NewServer("http://woc.invalid", nil, nil, nil)
	s.client = &http.Client{Transport: rawTxContextTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("request should not be sent")
	})}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.fetchRawTxFromWoC(ctx, testWoCTxid)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("raw endpoint called %d times with canceled context", calls)
	}
}

func TestFetchRawTxFromWoC_CancellationWhileReading(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewServer("http://woc.invalid", nil, nil, nil)
	s.client = &http.Client{Transport: rawTxContextTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       cancelingWoCBody{cancel: cancel},
		}, nil
	})}

	_, err := s.fetchRawTxFromWoC(ctx, testWoCTxid)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled while reading, got %v", err)
	}
}

// TestDecodeWoCMetadata_OversizeRejected: a body one byte over
// maxWoCMetadataBytes must be refused by the same size-cap error as the hex
// path's cap, just at the smaller metadata budget.
func TestDecodeWoCMetadata_OversizeRejected(t *testing.T) {
	body := bytes.NewReader(bytes.Repeat([]byte("a"), maxWoCMetadataBytes+1))
	var v map[string]interface{}
	err := decodeWoCMetadata(body, &v)
	assertTooLarge(t, err)
}

// TestDecodeWoCMetadata_AtCapAccepted: exactly maxWoCMetadataBytes of valid
// JSON still decodes, so the cap only refuses what is over it.
func TestDecodeWoCMetadata_AtCapAccepted(t *testing.T) {
	padding := maxWoCMetadataBytes - len(`{"block_hash":"x","pad":""}`)
	body := []byte(`{"block_hash":"x","pad":"` + strings.Repeat("a", padding) + `"}`)
	if len(body) != maxWoCMetadataBytes {
		t.Fatalf("test setup: body is %d bytes, want %d", len(body), maxWoCMetadataBytes)
	}
	var v struct {
		BlockHash string `json:"block_hash"`
	}
	if err := decodeWoCMetadata(bytes.NewReader(body), &v); err != nil {
		t.Fatalf("a body at the cap must decode, got: %v", err)
	}
	if v.BlockHash != "x" {
		t.Fatalf("expected block_hash=x, got %q", v.BlockHash)
	}
}

// TestTryWoCStatus_OversizeReplyIgnored is the call-site-level counterpart:
// findBlockHash's WoC status probe (serve.go's original :249, now
// fetch.go's tryWoCStatus) must come back empty — not panic, not decode
// garbage — when the status endpoint's reply exceeds the metadata cap.
func TestTryWoCStatus_OversizeReplyIgnored(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tx/{txid}/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"block_hash":"` + strings.Repeat("a", maxWoCMetadataBytes) + `"}`))
	})
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)

	s := NewServer(stub.URL, nil, nil, nil)
	if got := s.tryWoCStatus(testWoCTxid); got != "" {
		t.Fatalf("expected an oversize status reply to be ignored, got %q", got)
	}
}
