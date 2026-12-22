package gateway

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
)

type failingDirectoryFetch struct {
	*content.Server
	txid string
}

func (f failingDirectoryFetch) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	if txid == f.txid {
		return nil, "", errors.New("upstream unavailable")
	}
	return f.Server.Inscription(ctx, txid, vout)
}

func TestScopedDirectoryUpstreamFailureMatchesRefusal(t *testing.T) {
	for _, name := range []string{"plain map", "versioned map", "member"} {
		t.Run(name, func(t *testing.T) {
			f := newRealDirectoryFixture(t)
			target, failedOutpoint := "/content/"+f.latest+"/", f.latest
			index := &fixedDirectoryIndex{outpoints: map[string]bool{}, origins: map[string]bool{}}
			var admit string
			switch name {
			case "versioned map":
				target = "/content/" + f.origin + ":1/"
			case "member":
				index.outpoints[f.latest] = true
				failedOutpoint = f.entry
			}
			if name != "versioned map" {
				admit = failedOutpoint
			}
			txid, _, _ := strings.Cut(failedOutpoint, "_")
			f.mux = http.NewServeMux()
			f.mux.Handle("GET /content/{origin}/{path...}", newContentDirectory(failingDirectoryFetch{f.server, txid}))
			all := f.get(target)
			if all.Code != http.StatusBadGateway || all.Body.String() != "fetch failed\n" || all.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("all = %d %v %q", all.Code, all.Header(), all.Body.String())
			}
			f.server.SetServePolicy(content.ServeScoped, index)
			refused := f.get(target)
			if refused.Code != http.StatusNotFound || refused.Header().Get("Cache-Control") != "" {
				t.Fatalf("refusal = %d %v %q", refused.Code, refused.Header(), refused.Body.String())
			}
			if name == "versioned map" {
				index.origins[f.origin] = true
			} else {
				index.outpoints[admit] = true
			}
			f.server.SetServePolicy(content.ServeScoped, index)
			got := f.get(target)
			if got.Code != refused.Code || got.Body.String() != refused.Body.String() || !reflect.DeepEqual(got.Header(), refused.Header()) {
				t.Errorf("failure = %d %v %q, want %d %v %q", got.Code, got.Header(), got.Body.String(), refused.Code, refused.Header(), refused.Body.String())
			}
			if count := f.server.ServeStatus()["refused"]; count != int64(1) {
				t.Errorf("refused = %v, want 1", count)
			}
		})
	}
}
