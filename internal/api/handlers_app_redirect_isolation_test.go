package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

func TestAppRedirectUsesFirstTrackedOriginLabel(t *testing.T) {
	origin := strings.Repeat("1", 64) + "_0"
	latest := strings.Repeat("2", 64) + "_1"
	srv := testServer(t)
	srv.isolatedHost = isolatedTestParent
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{origin: {origin, latest}}, content: map[string]string{}, stable: map[string]bool{},
	}, time.Minute)
	seedRedirectListing(t, srv, "demo", latest)

	got := getAsClient(t, srv, "/app/demo", nil)
	want := "https://" + isolatedTestLabel(t, origin) + "." + isolatedTestParent + "/content/" + latest
	if got.Code != http.StatusFound || got.Header().Get("Location") != want {
		t.Fatalf("redirect = %d to %q, want first-origin label %q", got.Code, got.Header().Get("Location"), want)
	}
}

func TestAppRedirectFallsBackToRequestedIsolatedLabel(t *testing.T) {
	outpoint := strings.Repeat("3", 64) + "_2"
	for _, tc := range []struct {
		name string
		wire func(*content.Server)
	}{
		{"untracked origin", func(server *content.Server) {
			server.SetVersions(goldenVersions{versions: map[string][]string{}, content: map[string]string{}, stable: map[string]bool{}}, time.Minute)
		}},
		{"resolver failure", func(server *content.Server) { server.SetVersions(isolationFailingVersions{}, time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t)
			srv.isolatedHost = isolatedTestParent
			tc.wire(srv.ContentServer())
			seedRedirectListing(t, srv, "demo", outpoint)
			got := getAsClient(t, srv, "/app/demo", nil)
			want := "https://" + isolatedTestLabel(t, outpoint) + "." + isolatedTestParent + "/content/" + outpoint
			if got.Code != http.StatusFound || got.Header().Get("Location") != want {
				t.Fatalf("redirect = %d to %q, want %q", got.Code, got.Header().Get("Location"), want)
			}
		})
	}
}
