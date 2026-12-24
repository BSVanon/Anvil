package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gossip"
)

const (
	silenceKeyA  = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	silenceKeyB  = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	silenceLimit = 15 * time.Minute
)

type silenceClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *silenceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *silenceClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func silenceServer(t *testing.T, clock *silenceClock, watch ...string) *Server {
	t.Helper()
	mgr := gossip.NewManager(gossip.ManagerConfig{WatchPeers: watch, PeerSilenceAfter: silenceLimit, WatchClock: clock.Now})
	t.Cleanup(mgr.Stop)
	return testServerWithConfig(t, func(cfg *ServerConfig) { cfg.GossipMgr = mgr })
}

func doctorBody(t *testing.T, srv *Server) (raw []byte, results []doctor.Result) {
	t.Helper()
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "test-token", "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET /admin/doctor = %d", response.Code)
	}
	var body struct {
		Results []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return response.Body.Bytes(), body.Results
}

func silenceRow(results []doctor.Result) (doctor.Result, bool) {
	for _, result := range results {
		if result.ID == doctor.PeerSilenceID {
			return result, true
		}
	}
	return doctor.Result{}, false
}

func TestPeerSilenceRowAbsentWhenNothingIsWatched(t *testing.T) {
	clock := &silenceClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	srv := silenceServer(t, clock)
	clock.advance(48 * time.Hour)
	raw, results := doctorBody(t, srv)
	if _, present := silenceRow(results); present {
		t.Fatal("mesh.peer_silence present with ops.watch_peers empty")
	}
	if strings.Contains(string(raw), "peer_silence") || strings.Contains(string(raw), "silent_peers") {
		t.Fatal("the unset answer mentions the row")
	}
}

func TestPeerSilenceRowIsOkThenWarnThenNamesTheSilentPeers(t *testing.T) {
	clock := &silenceClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	srv := silenceServer(t, clock, silenceKeyB, silenceKeyA)

	_, results := doctorBody(t, srv)
	row, present := silenceRow(results)
	if !present || row.Status != doctor.StatusOK || row.Fields["watched"] != float64(2) || row.Fields["silent"] != float64(0) {
		t.Fatalf("within the limit of start the row = %+v present=%v", row, present)
	}
	if _, named := row.Fields["silent_peers"]; named {
		t.Fatalf("ok row names peers: %+v", row.Fields)
	}

	clock.advance(silenceLimit + time.Second)
	_, results = doctorBody(t, srv)
	row, _ = silenceRow(results)
	peers, _ := row.Fields["silent_peers"].([]any)
	if row.Status != doctor.StatusWarn || row.Fields["watched"] != float64(2) || row.Fields["silent"] != float64(2) ||
		len(peers) != 2 || peers[0] != silenceKeyA || peers[1] != silenceKeyB {
		t.Fatalf("past the limit the row = %+v", row)
	}
	if row.Summary != "check needs attention" {
		t.Fatalf("summary %q is not the fixed one", row.Summary)
	}
}

func TestPeerSilenceRowStaysOffScopedCallsAndPublicRoutes(t *testing.T) {
	clock := &silenceClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	srv := silenceServer(t, clock, silenceKeyA)
	clock.advance(2 * silenceLimit)

	report, _ := srv.collectAdminDoctor(context.Background(), true)
	if _, present := silenceRow(report.Results); present {
		t.Fatal("a scoped call received the peer-silence row")
	}
	report, _ = srv.collectAdminDoctor(context.Background(), false)
	if row, present := silenceRow(report.Results); !present || row.Status != doctor.StatusWarn {
		t.Fatalf("the operator call lost the row: %+v", row)
	}

	if response := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "wrong-token", ""); response.Code == http.StatusOK ||
		strings.Contains(response.Body.String(), silenceKeyA) {
		t.Fatalf("doctor answered a caller without the operator token: %d", response.Code)
	}
	for _, path := range []string{"/status", "/mesh/status", "/stats", "/.well-known/anvil", "/mesh/nodes"} {
		response := tokenAdminRequest(srv, http.MethodGet, path, "", "")
		if strings.Contains(response.Body.String(), silenceKeyA) || strings.Contains(response.Body.String(), "peer_silence") {
			t.Fatalf("%s exposes the watch list or the row: %s", path, response.Body.String())
		}
	}
}

// timeVaryingDoctorFields lists the doctor fields that read the wall clock and
// so can differ between two calls made a second apart. headers.sync_lag
// reports time.Since(tip header timestamp) in whole seconds
// (headersSyncLagSecs, mesh_status.go) with no clock seam, so its seconds move
// as soon as a call lands on the next second. Only these are normalised; every
// other field is compared byte for byte.
var timeVaryingDoctorFields = map[string][]string{"headers.sync_lag": {"seconds"}}

// comparableDoctorAnswer returns one GET /admin/doctor answer as a string for
// comparison: generated_at and the time-varying fields above are dropped, and
// the mesh.peer_silence row too when dropRow is set.
func comparableDoctorAnswer(t *testing.T, srv *Server, dropRow bool) string {
	t.Helper()
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "test-token", "")
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var results []json.RawMessage
	if err := json.Unmarshal(body["results"], &results); err != nil {
		t.Fatal(err)
	}
	kept := make([]json.RawMessage, 0, len(results))
	for _, raw := range results {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		var id string
		_ = json.Unmarshal(row["id"], &id)
		if dropRow && id == doctor.PeerSilenceID {
			continue
		}
		if names := timeVaryingDoctorFields[id]; len(names) > 0 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(row["fields"], &fields); err != nil {
				t.Fatalf("%s row has no fields object: %v", id, err)
			}
			for _, name := range names {
				if _, present := fields[name]; !present {
					t.Fatalf("%s row has no %s field to normalise", id, name)
				}
				delete(fields, name)
			}
			row["fields"], _ = json.Marshal(fields)
			raw, _ = json.Marshal(row)
		}
		kept = append(kept, raw)
	}
	body["results"], _ = json.Marshal(kept)
	delete(body, "generated_at")
	out, _ := json.Marshal(body)
	return string(out)
}

func TestDoctorAnswerIsByteIdenticalWithTheKeyUnset(t *testing.T) {
	clock := &silenceClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	unset := silenceServer(t, clock)
	watching := silenceServer(t, clock, silenceKeyA)
	clock.advance(2 * silenceLimit)

	if comparableDoctorAnswer(t, unset, false) != comparableDoctorAnswer(t, watching, true) {
		t.Fatal("the report differs from the unset one beyond the mesh.peer_silence row")
	}
}

// With a watch list set but no mesh, nothing can be observed: the row is
// skipped with a fixed code rather than silently absent. Without a list it
// stays absent.
func TestPeerSilenceRowIsSkippedWhenAListIsSetWithNoMesh(t *testing.T) {
	for _, wanted := range []bool{false, true} {
		srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.Admin.PeerWatchWanted = wanted })
		raw, results := doctorBody(t, srv)
		row, present := silenceRow(results)
		if !wanted {
			if present || strings.Contains(string(raw), "peer_silence") {
				t.Fatalf("row present with no list: %+v", row)
			}
			continue
		}
		if !present || row.Status != doctor.StatusSkipped || row.Code != doctor.CodeNotApplicable || len(row.Fields) != 0 {
			t.Fatalf("list set, mesh off: row = %+v present=%v", row, present)
		}
		report, _ := srv.collectAdminDoctor(context.Background(), true)
		if _, present := silenceRow(report.Results); present {
			t.Fatal("a scoped call received the skipped row")
		}
	}
}
