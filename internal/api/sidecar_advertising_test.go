package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/version"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestSidecarDiscoveryAllowListAndFilter(t *testing.T) {
	srv := testServerWithOverlay(t)
	dir := t.TempDir()
	reg := sidecar.New(dir, nil)
	get := func(path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	// The self-node timestamp is generated per read. Compare every other byte.
	mesh := func() string {
		return regexp.MustCompile(`"last_seen":"[^"]+"`).ReplaceAllString(get("/mesh/nodes"), `"last_seen":""`)
	}
	baseManifest, baseMesh := get("/.well-known/anvil"), mesh()
	srv.SetSidecars(reg)
	require.Equal(t, baseManifest, get("/.well-known/anvil"))
	require.Equal(t, baseMesh, mesh())
	entry := sidecar.DefaultEntry("hidden", "http://127.0.0.1:12345")
	entry.Advertise = false
	require.NoError(t, reg.Add(entry))
	require.Equal(t, baseManifest, get("/.well-known/anvil"))
	require.Equal(t, baseMesh, mesh())
	entry.Name, entry.Description, entry.Advertise = "visible", "Example service", true
	entry.BasePath, entry.HealthPath = "/private-base", "/private-health"
	entry.Events, entry.Scopes = []string{"envelope.stored"}, []string{sidecar.ScopePublish}
	require.NoError(t, reg.Add(entry))
	entry.Name, entry.Pricing, entry.MaxPriceSats = "quote", sidecar.PricingSidecar, 22
	require.NoError(t, reg.Add(entry))
	const fixed = `{"name":"visible","description":"Example service","path":"/svc/visible/","methods":["GET","POST"],"auth":"brc31","price_sats":0}`
	const dynamic = `{"name":"quote","description":"Example service","path":"/svc/quote/","methods":["GET","POST"],"auth":"brc31","pricing":"dynamic","max_price_sats":22}`
	var manifest struct{ Sidecars json.RawMessage }
	require.NoError(t, json.Unmarshal([]byte(get("/.well-known/anvil")), &manifest))
	require.JSONEq(t, "["+dynamic+","+fixed+"]", string(manifest.Sidecars))

	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	peerPayload := `{"node":"peer","services":[` + fixed[:len(fixed)-1] +
		`,"upstream":"private-peer","secret":"peer-supplied"},` +
		`{"name":"bad","path":"http://127.0.0.1:12345","methods":["GET"],"auth":"none","price_sats":0}]}`
	hb := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: peerPayload, TTL: 300, Timestamp: time.Now().Unix()}
	hb.Sign(key)
	require.NoError(t, srv.envelopeStore.Ingest(hb))
	var filtered struct {
		Nodes []struct {
			Identity string
			Services json.RawMessage
		}
		Total int
	}
	opts := get("/mesh/nodes?service=visible")
	require.NoError(t, json.Unmarshal([]byte(opts), &filtered))
	require.Equal(t, 1, filtered.Total)
	require.Len(t, filtered.Nodes, 1)
	require.Equal(t, hb.Pubkey, filtered.Nodes[0].Identity)
	require.JSONEq(t, "["+fixed+"]", string(filtered.Nodes[0].Services))
	require.Contains(t, get("/mesh/nodes?service=hidden"), `"total":0`)

	srv.publicationPolicy = gossip.NewPublicationPolicy(gossip.PublicationPolicyConfig{Closed: true})
	require.NotContains(t, get("/mesh/nodes?service=visible"), "/svc/")
	require.NotContains(t, get("/.well-known/anvil"), `"sidecars"`)
}

func TestMeshServiceQueriesPreserveLegacyDirectory(t *testing.T) {
	srv := testServerWithOverlay(t)
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	stable := regexp.MustCompile(`"(last_seen|heartbeat_age_secs)":("[^"]+"|[0-9]+)`)
	get := func(query string) string {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mesh/nodes"+query, nil))
		require.Equal(t, 200, w.Code, w.Body.String())
		return stable.ReplaceAllString(w.Body.String(), `"$1":null`)
	}

	// In v3.10.0 both query parameters are ignored.
	base := get("")
	const self = `{"count":1,"nodes":[{"identity":"","name":"anvil","version":%q,"url":"","last_seen":null,"evidence":{"self":true,"direct_peer":false,"heartbeat":false,"overlay":false}}],"private_count":0,"private_nodes":[],"total":1,"truncated":false}`
	require.Equal(t, fmt.Sprintf(self+"\n", version.Version), base)
	require.Equal(t, base, get("?include=services"))
	require.Contains(t, get("?service=sample"), `"nodes":[]`)

	key, _ := ec.PrivateKeyFromBytes([]byte{3})
	hb := envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", TTL: 300, Timestamp: time.Now().Unix() - 2,
		Payload: `{"node":"peer","height":12}`}
	hb.Sign(key)
	require.NoError(t, srv.envelopeStore.Ingest(&hb))
	base = get("")
	const withPeer = `{"count":2,"nodes":[{"identity":"","name":"anvil","version":%q,"url":"","topics":["mesh:heartbeat"],"last_seen":null,"evidence":{"self":true,"direct_peer":false,"heartbeat":false,"overlay":false}},{"identity":"02f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9","name":"peer","version":"","url":"","height":12,"last_seen":null,"evidence":{"self":false,"direct_peer":false,"heartbeat":true,"overlay":false,"heartbeat_age_secs":null}}],"private_count":0,"private_nodes":[],"total":2,"truncated":false}`
	require.Equal(t, fmt.Sprintf(withPeer+"\n", version.Version), base)
	hb.Timestamp++
	hb.Payload = `{"node":"peer","height":12,"services":[{"name":"sample","path":"/svc/sample/","methods":["GET"],"auth":"none","price_sats":0}]}`
	hb.Sign(key)
	require.NoError(t, srv.envelopeStore.Ingest(&hb))
	require.Equal(t, base, get(""))
	require.Contains(t, get("?include=services"), `"total":2`)
	require.Contains(t, get("?include=services"), `"services":[{"name":"sample"`)
	require.Contains(t, get("?service=sample"), `"total":1`)
	require.Contains(t, get("?service=sample"), `"services":[{"name":"sample"`)
}

func TestMeshServiceQueryRejectsMalformedInput(t *testing.T) {
	srv := testServerWithOverlay(t)
	for _, query := range []string{"service=%ZZ", "service=", "service=one&service=two", "service=UP", "include=bad", "include=services&include=services"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mesh/nodes?"+query, nil))
		require.Equal(t, 400, w.Code, query)
		require.Contains(t, w.Body.String(), "ERR_MESH_SERVICE_QUERY")
		require.NotContains(t, w.Body.String(), `"nodes"`)
	}
}

func TestMeshServiceQueryCapsOtherwiseValidQuery(t *testing.T) {
	srv := testServerWithOverlay(t)
	const prefix = "service=sample&padding="
	for _, tc := range []struct{ size, status int }{{1024, http.StatusOK}, {1025, http.StatusBadRequest}} {
		w := httptest.NewRecorder()
		query := prefix + strings.Repeat("x", tc.size-len(prefix))
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mesh/nodes?"+query, nil))
		require.Equal(t, tc.status, w.Code, "query length %d", tc.size)
		if tc.status == http.StatusBadRequest {
			require.Contains(t, w.Body.String(), "ERR_MESH_SERVICE_QUERY")
		}
	}
}

func TestRestrictedSidecarX402MatchesNodeOnlyResponse(t *testing.T) {
	srv := catalogServer(t, true)
	srv.paymentGate.arcClient = usePaymentTransport(t, nil)
	get := func() string {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil))
		require.Equal(t, 200, w.Code)
		return w.Body.String()
	}
	baseline := get()
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	addSidecar(t, srv, "paid", func(e *sidecar.Entry) { e.Auth, e.PriceSats = "none", 7 })
	require.Contains(t, get(), "/svc/paid/")
	for _, cfg := range []gossip.PublicationPolicyConfig{
		{Closed: true}, {Unlisted: true}, {AllowedPeers: []string{"peer"}},
	} {
		srv.publicationPolicy = gossip.NewPublicationPolicy(cfg)
		require.Equal(t, baseline, get())
		require.Empty(t, srv.advertisedSidecarPayments())
	}
}
