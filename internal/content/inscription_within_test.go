package content

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txsource"
)

type pinnedInscriptionSources struct {
	events  chan string
	release chan struct{}
	raw     string
}

func (p *pinnedInscriptionSources) FetchRawTx(string) (string, error) {
	p.events <- "individual"
	<-p.release
	return p.raw, nil
}

func (p *pinnedInscriptionSources) LookupCachedTx(string) (string, bool) {
	p.events <- "block cache"
	return "", false
}

func (p *pinnedInscriptionSources) FetchTxFromBlock(string, string) (string, error) {
	p.events <- "block"
	<-p.release
	return p.raw, nil
}

func TestInscriptionWithinSkipsP2P(t *testing.T) {
	const body, kind = "hello-gateway", "text/plain"
	tx := buildTestTx([][]byte{buildBProtocolScript("19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut", []byte(body), kind)})
	txid := realTxid(tx)
	for _, source := range []string{"individual", "block"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &pinnedInscriptionSources{events: make(chan string, 16), release: make(chan struct{}), raw: hex.EncodeToString(tx)}
				release := sync.OnceFunc(func() { close(p.release) })
				defer release()
				netguard.SetRoundTripperForTest(t, rawTxContextTransport(func(req *http.Request) (*http.Response, error) {
					switch path := req.URL.Path; {
					case strings.HasSuffix(path, "/hex"):
						p.events <- "provider hex"
						if source == "individual" {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
					case strings.HasSuffix(path, "/status"):
						p.events <- "provider status"
						body := io.NopCloser(strings.NewReader(`{"block_hash":"test-block"}`))
						return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
					default:
						t.Errorf("unexpected source request %s", path)
						return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
					}
				}))
				var individual TxSource
				if source == "individual" {
					individual = p
				}
				s := NewServer("https://provider.example", individual, p, nil)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, _, err := s.InscriptionWithin(ctx, txid, 0, int64(len(tx)))
					done <- err
				}()
				select {
				case err := <-done:
					switch source {
					case "individual":
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Errorf("bounded read = %v, want its deadline", err)
						}
					case "block":
						if err == nil || !strings.Contains(err.Error(), "all sources failed") {
							t.Errorf("bounded read = %v, want a source miss", err)
						}
					}
				case <-time.After(2 * time.Second):
					t.Error("bounded read remained pinned after its deadline")
				}
				assertSources := func(want ...string) {
					t.Helper()
					var got []string
					for len(p.events) != 0 {
						got = append(got, <-p.events)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("sources = %v, want %v", got, want)
					}
				}
				assertSources("provider hex")

				release()
				served, servedKind, err := s.Inscription(t.Context(), txid, 0)
				if err != nil || string(served) != body || servedKind != kind {
					t.Fatalf("ordinary inscription = %q, %q, %v", served, servedKind, err)
				}
				if source == "individual" {
					assertSources("block cache", "individual")
				} else {
					assertSources("block cache", "provider hex", "provider status", "block")
				}
			})
		})
	}
}

func TestInscriptionWithinExactCapAndServingParity(t *testing.T) {
	const body, kind = "hello-gateway", "text/plain"
	tx := buildTestTx([][]byte{buildBProtocolScript("19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut", []byte(body), kind)})
	txid := realTxid(tx)
	for _, source := range []string{"fallback", "configured", "folder"} {
		t.Run(source, func(t *testing.T) {
			s := newWoCStub(t, nil, nil)
			if source != "folder" {
				s = newWoCStub(t, []byte(hex.EncodeToString(tx)+"\r\n"), nil)
				if source == "configured" {
					providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain},
						txsource.URLOverrides{WhatsOnChain: s.wocURL}, nil)
					if err != nil {
						t.Fatal(err)
					}
					s.SetProviders(providers)
				}
			} else {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, txid+".tx"), tx, 0o600); err != nil {
					t.Fatal(err)
				}
				s.SetTxFolder(txsource.NewFolderSource(dir, 1<<20, nil))
			}
			served, servedKind, err := s.Inscription(t.Context(), txid, 0)
			if err != nil || string(served) != body || servedKind != kind {
				t.Fatalf("ordinary inscription = %q, %q, %v", served, servedKind, err)
			}
			limited, limitedKind, err := s.InscriptionWithin(t.Context(), txid, 0, int64(len(tx)))
			if err != nil || !bytes.Equal(served, limited) || limitedKind != servedKind {
				t.Fatalf("exact-cap inscription = %q, %q, %v", limited, limitedKind, err)
			}
			if data, kind, err := s.InscriptionWithin(t.Context(), txid, 0, int64(len(tx)-1)); !errors.Is(err, ErrInscriptionTooLarge) || data != nil || kind != "" {
				t.Fatalf("over-cap inscription = %q, %q, %v", data, kind, err)
			}
		})
	}
}
