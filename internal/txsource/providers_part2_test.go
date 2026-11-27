package txsource

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func part2Response(req *http.Request, code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func part2Proof(txid string, index int, node string) string {
	return fmt.Sprintf(`{"index":%d,"txOrId":%q,"target":%q,"nodes":[%s]}`,
		index, txid, strings.Repeat("01", 32), node)
}

func setProofTransports(p *Providers, hits *atomic.Int32) {
	for _, c := range p.clients {
		client := c
		client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			body := part2Proof(fixtureTxid, 0, `"`+strings.Repeat("02", 32)+`"`)
			if client.proofIsArray {
				body = "[" + body + "]"
			}
			return part2Response(req, http.StatusOK, body), nil
		})
	}
}

func callProofAPI(ctx context.Context, p *Providers, each bool) error {
	if each {
		return p.FetchProofEach(ctx, fixtureTxid, func(Proof) error { return nil })
	}
	_, err := p.FetchProof(ctx, fixtureTxid)
	return err
}

func TestProofFetchesWaitForRealGapsWithConcurrentCallers(t *testing.T) {
	for _, each := range []bool{false, true} {
		name := "FetchProof"
		if each {
			name = "FetchProofEach"
		}
		t.Run(name, func(t *testing.T) {
			p, err := NewProviders(DefaultOrder, URLOverrides{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var hits atomic.Int32
			setProofTransports(p, &hits)
			for _, c := range p.clients {
				if !c.gate.allow() {
					t.Fatalf("could not make %s briefly busy", c.name)
				}
			}

			const callers = 4
			start := make(chan struct{})
			errs := make(chan error, callers)
			var wg sync.WaitGroup
			for range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					errs <- callProofAPI(ctx, p, each)
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("proof fetch after pacing wait: %v", err)
				}
			}
			if got := hits.Load(); got != callers {
				t.Fatalf("HTTP requests = %d, want %d successful callers", got, callers)
			}
		})
	}
}

func TestProofFetchContextEndsDuringPacingWait(t *testing.T) {
	for _, each := range []bool{false, true} {
		p, err := NewProviders(DefaultOrder, URLOverrides{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var hits atomic.Int32
		setProofTransports(p, &hits)
		for _, c := range p.clients {
			if !c.gate.allow() {
				t.Fatal("could not prime gate")
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		err = callProofAPI(ctx, p, each)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("each=%v: error = %v, want context deadline", each, err)
		}
		if hits.Load() != 0 {
			t.Fatalf("each=%v: %d request(s) made after the context ended", each, hits.Load())
		}
		for _, c := range p.clients {
			c.gate.gap = 0
		}
		if err := callProofAPI(context.Background(), p, each); err != nil {
			t.Fatalf("each=%v: a later fetch was poisoned by the canceled one: %v", each, err)
		}
	}
}

func TestFetchProofMalformedNodeTriesNextProvider(t *testing.T) {
	badNodes := []string{`"zz"`, `""`, `null`, `"abcd"`, `"` + strings.Repeat("a", 63) + `"`, `"` + strings.Repeat("a", 65) + `"`, `"` + strings.Repeat("z", 64) + `"`}
	for _, bad := range badNodes {
		t.Run(fmt.Sprintf("shape_%d_%x", len(bad), bad[0]), func(t *testing.T) {
			p, err := NewProviders([]string{BananaBlocks, Bitails}, URLOverrides{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return part2Response(req, http.StatusOK, part2Proof(fixtureTxid, 0, bad)), nil
			})
			p.clients[1].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return part2Response(req, http.StatusOK, part2Proof(fixtureTxid, 1, `"`+strings.Repeat("03", 32)+`"`)), nil
			})
			proof, err := p.FetchProof(context.Background(), fixtureTxid)
			if err != nil {
				t.Fatalf("malformed first proof stopped fallback: %v", err)
			}
			if proof.Source != Bitails {
				t.Fatalf("source = %q, want bitails", proof.Source)
			}
		})
	}
}

func TestFetchProofEachTriesEveryWhatsOnChainArrayEntry(t *testing.T) {
	p, err := NewProviders([]string{WhatsOnChain}, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := "[" + part2Proof(fixtureTxid, 1, `"`+strings.Repeat("04", 32)+`"`) + "," +
		part2Proof(fixtureTxid, 2, `"`+strings.Repeat("05", 32)+`"`) + "]"
	var hits atomic.Int32
	p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		return part2Response(req, http.StatusOK, body), nil
	})
	var seen []uint64
	err = p.FetchProofEach(context.Background(), fixtureTxid, func(proof Proof) error {
		seen = append(seen, proof.Index)
		if proof.Index == 1 {
			return errors.New("first entry did not check out")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(seen) != "[1 2]" || hits.Load() != 1 {
		t.Fatalf("entries seen %v over %d HTTP request(s), want [1 2] over one", seen, hits.Load())
	}
}

func TestWhatsOnChainRawJSONFallback(t *testing.T) {
	raw := []byte{1, 3, 3, 7}
	txid := realTxid(raw)
	p, err := NewProviders([]string{WhatsOnChain}, URLOverrides{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	var mu sync.Mutex
	p.clients[0].http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(req.URL.Path, "/hex") {
			return part2Response(req, http.StatusNotFound, ""), nil
		}
		return part2Response(req, http.StatusOK, fmt.Sprintf(`{"hex":%q}`, hex.EncodeToString(raw))), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, source, err := p.FetchRawTx(ctx, txid)
	if err != nil || source != WhatsOnChain || string(got) != string(raw) {
		t.Fatalf("fallback = %x, %q, %v", got, source, err)
	}
	if fmt.Sprint(paths) != fmt.Sprintf("[/v1/bsv/main/tx/%s/hex /v1/bsv/main/tx/%s]", txid, txid) {
		t.Fatalf("paths = %v", paths)
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	header := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	got := retryAfter(header)
	if got < 118*time.Second || got > 2*time.Minute {
		t.Fatalf("retryAfter(%q) = %v, want about two minutes", header, got)
	}
}
