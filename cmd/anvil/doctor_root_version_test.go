//go:build unix

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// nodeStatusServer is a node API whose /status reports version.
func nodeStatusServer(t *testing.T, version string) *httptest.Server {
	t.Helper()
	node, _ := nodeStatusServerAcceptingAfter(t, version, 0)
	return node
}

// delayedAccept is a listener whose every Accept waits until the kernel holds
// a connection for it that it has not accepted, and then starts delay before
// it accepts. The delay therefore never runs while no client is waiting, so a
// check that does not wait for the accept meets an unaccepted connection.
type delayedAccept struct {
	net.Listener
	delay  time.Duration
	once   sync.Once
	closed chan struct{}
	// pending counts the Accepts that saw a connection waiting.
	pending atomic.Int32
}

func (l *delayedAccept) Accept() (net.Conn, error) {
	if waitConnectionPending(l.Addr(), l.closed) {
		l.pending.Add(1)
	}
	select {
	case <-time.After(l.delay):
	case <-l.closed:
	}
	return l.Listener.Accept()
}

func (l *delayedAccept) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

// nodeStatusServerAcceptingAfter is nodeStatusServer whose listener accepts
// each connection only delay after it is pending; the listener it returns is
// nil when delay is 0.
func nodeStatusServerAcceptingAfter(t *testing.T, version string, delay time.Duration) (*httptest.Server, *delayedAccept) {
	t.Helper()
	node := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"version":"` + version + `"}`))
	}))
	var delayed *delayedAccept
	if delay > 0 {
		delayed = &delayedAccept{Listener: node.Listener, delay: delay, closed: make(chan struct{})}
		node.Listener = delayed
	}
	node.Start()
	t.Cleanup(node.Close)
	return node, delayed
}

// Root's binary.version_match compares the installed binary with what the
// node's own daemon reports on its local /status, and names the unit.
func TestRootVersionMatchAsksTheNodesDaemon(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	cases := []struct {
		name    string
		apiURL  func(t *testing.T) string
		want    doctor.Status
		install string
	}{
		{"installed newer than running", func(t *testing.T) string { return nodeStatusServer(t, "3.10.1").URL }, doctor.StatusFail, "3.10.2"},
		{"equal", func(t *testing.T) string { return nodeStatusServer(t, "3.10.2").URL }, doctor.StatusOK, "3.10.2"},
		{"daemon not answering", func(*testing.T) string { return closedURL }, doctor.StatusSkipped, "3.10.2"},
		{"no config to find the API", func(*testing.T) string { return "" }, doctor.StatusSkipped, "3.10.2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, node := healthyRootDoctorDeps(t)
			deps.runningVersion = doctorRunningVersion // the production probe
			deps.binaryVersion = func() string { return tc.install }
			node.APIURL = tc.apiURL(t)
			got := rootRows(t, deps, node)["binary.version_match"]
			if got.Status != tc.want || got.Fields["unit"] != node.Service+".service" {
				t.Fatalf("binary.version_match = %+v, want %s for %s", got, tc.want, node.Service)
			}
		})
	}
}

// The writer finds each node's API from its own config's api_listen.
func TestWriteRootObservationsAsksEachNodeOnItsOwnAPI(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	api := nodeStatusServer(t, "3.10.1")
	port := api.URL[strings.LastIndex(api.URL, ":")+1:]
	config := "[node]\ndata_dir = \"" + node.DataDir + "\"\napi_listen = \"127.0.0.1:" + port + "\"\n"
	if err := os.WriteFile(node.ConfigPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	deps.runningVersion = doctorRunningVersion
	if err := writeRootObservations(deps, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	file, _, _ := readWrittenRootObservation(t, doctor.RootObservationPath(deps.observationDir, node.ConfigPath))
	for _, result := range file.Results {
		if result.ID == "binary.version_match" {
			if result.Status != doctor.StatusFail {
				t.Fatalf("binary.version_match = %+v, want fail: installed 3.10.2, daemon 3.10.1", result)
			}
			return
		}
	}
	t.Fatal("no binary.version_match row")
}

// A config that did not load as written falls back to defaults, whose
// api_listen can name another node's port. The writer never asks that port:
// the node's version is unknown and the row reads skipped.
func TestWriteRootObservationsDoesNotAskTheDefaultedConfigsPort(t *testing.T) {
	for name, tc := range map[string]struct {
		config func(dataDir string) string
		want   []string // the API URLs the version probe is asked at
	}{
		"loads as written": {func(dataDir string) string {
			return "[node]\ndata_dir = \"" + dataDir + "\"\napi_listen = \"127.0.0.1:4321\"\n"
		}, []string{"http://127.0.0.1:4321"}},
		"does not parse": {func(dataDir string) string {
			return "[node]\ndata_dir = \"" + dataDir + "\"\napi_listen = \"127.0.0.1:4321\"\n[broken\n"
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			deps, node := healthyRootDoctorDeps(t)
			if err := os.WriteFile(node.ConfigPath, []byte(tc.config(node.DataDir)), 0o600); err != nil {
				t.Fatal(err)
			}
			var asked []string
			deps.runningVersion = func(apiURL string) string {
				asked = append(asked, apiURL)
				return ""
			}
			if err := writeRootObservations(deps, rootWriterNow); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(asked, tc.want) {
				t.Fatalf("the version probe was asked at %q, want %q", asked, tc.want)
			}
		})
	}
}
