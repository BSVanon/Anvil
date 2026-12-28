package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

const (
	faultStopStatus  = 37
	faultChildMarker = "fault-harness-child"
)

type faultProcessAttempt struct {
	Dir, ARC, SHIP string
	BEEF           []byte
	Topics         []string
	Mode           engine.SumbitMode
	Route          string
	Watch          []faultAdmissionWatch
	Operation      string
	Payload        json.RawMessage
	TraceBoot      bool
	Fault          faultKind
	Cut            int
}

// A case selects a child operation by registering it during test binary initialization.
// An empty operation runs the built-in SDK or HTTP submission.
type faultChildOperation func(*testing.T, *faultNode, faultProcessAttempt, *faultStepTransport) faultProcessResult

var faultChildOperations = map[string]faultChildOperation{}

func registerFaultChildOperation(name string, run faultChildOperation) {
	if name == "" || run == nil || faultChildOperations[name] != nil {
		panic("invalid or duplicate fault child operation: " + name)
	}
	faultChildOperations[name] = run
}

type faultAdmissionWatch struct {
	Topic string
	Index uint32
}

type faultProcessResult struct {
	Steps        []faultStep
	Status       int
	Error        string
	NetworkError string
	BootCut      bool
}

func faultProcessFixture(t *testing.T, tx *transaction.Transaction, topics []string) faultProcessAttempt {
	t.Helper()
	body, err := tx.AtomicBEEF(false)
	require.NoError(t, err)
	return faultProcessAttempt{BEEF: body, Topics: topics, Mode: engine.SubmitModeHistorical}
}

func (a faultProcessAttempt) run(t *testing.T, dir string, injection faultKind, cut int, clean []faultStep) faultProcessResult {
	t.Helper()
	a.Dir, a.Fault, a.Cut = dir, injection, cut
	data, err := json.Marshal(a)
	require.NoError(t, err)
	path := filepath.Join(dir, "attempt.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFaultHarnessProcessChild$", "--", faultChildMarker, path)
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
	log, err := cmd.CombinedOutput()
	bootFailed := err != nil && a.TraceBoot && injection == faultFullDisk
	if injection == faultStop || injection == faultPowerLoss {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "%s", log)
		require.Equal(t, faultStopStatus, exit.ExitCode(), "%s", log)
	} else if bootFailed {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "%s", log)
		require.Equal(t, 1, exit.ExitCode(), "%s", log)
		require.Contains(t, string(log), syscall.ENOSPC.Error(), "boot failed for an unexpected reason")
	} else {
		require.NoError(t, err, "%s", log)
	}
	report, err := os.ReadFile(path + ".result")
	require.NoError(t, err)
	var result faultProcessResult
	require.NoError(t, json.Unmarshal(report, &result))
	require.Equal(t, bootFailed, result.BootCut, "%s", log)
	require.Empty(t, result.NetworkError, "fixture outbound HTTP")
	if cut > 0 {
		require.GreaterOrEqual(t, len(clean), cut, "cut exceeds the clean trace")
		require.GreaterOrEqual(t, len(result.Steps), cut, "cut was not reached: %v", result)
		require.Equal(t, clean[:cut], result.Steps[:cut], "attempt diverged before the cut")
	} else {
		require.Empty(t, result.Error, "clean attempt failed")
		if a.Route != "" {
			require.Equal(t, http.StatusOK, result.Status, "%s", log)
		}
		require.NotEmpty(t, result.Steps)
		require.Equal(t, faultSuccess, result.Steps[len(result.Steps)-1])
	}
	return result
}

// A helper process is required because a panic unwinds user defers and can be
// recovered in HTTP or SDK code. Exit here leaves the DB to recover on reopen.
func TestFaultHarnessProcessChild(t *testing.T) {
	// During a normal run the parent tests dispatch this entry point themselves.
	start := slices.Index(os.Args, "--")
	if start < 0 || start+1 >= len(os.Args) || os.Args[start+1] != faultChildMarker {
		return
	}
	require.Len(t, os.Args[start+1:], 2, "child marker requires one attempt path")
	path := os.Args[start+2]
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var a faultProcessAttempt
	require.NoError(t, json.Unmarshal(data, &a))
	save := func(result faultProcessResult) {
		data, err := json.Marshal(result)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path+".result", data, 0o600))
	}
	var network *faultNetwork
	if a.ARC != "" {
		network = &faultNetwork{arcURL: a.ARC}
	}
	journal := &faultJournal{}
	transport := &faultStepTransport{base: &http.Transport{}, journal: journal}
	for _, endpoint := range append(strings.Fields(a.SHIP), a.ARC) {
		if endpoint == "" {
			continue
		}
		u, err := url.Parse(endpoint)
		require.NoError(t, err)
		require.True(t, net.ParseIP(u.Hostname()).IsLoopback(), "child endpoint must bind loopback: %s", endpoint)
		transport.hosts = append(transport.hosts, u.Host)
	}
	netguard.SetRoundTripperForTest(t, transport)
	prior := http.DefaultClient.Transport
	http.DefaultClient.Transport = transport
	t.Cleanup(func() {
		http.DefaultClient.Transport = prior
		transport.base.CloseIdleConnections()
	})
	var booted atomic.Bool
	arm := func() {
		journal.arm(a.Fault, a.Cut, func(steps []faultStep) {
			fullDisk := a.Fault == faultFullDisk
			if fullDisk && booted.Load() {
				return
			}
			// Save a boot cut before ENOSPC can make the runtime exit.
			save(faultProcessResult{Steps: steps, NetworkError: transport.failure(), BootCut: fullDisk})
			if !fullDisk {
				os.Exit(faultStopStatus)
			}
		})
	}
	if a.TraceBoot {
		arm()
	}
	node := newFaultNodeWithJournal(t, a.Dir, network, journal)
	booted.Store(true)
	if a.SHIP != "" {
		node.rt.v3Eng.Advertiser = publicationAdvertiser{}
		node.rt.v3Eng.SLAPTrackers = strings.Split(a.SHIP, " ")
	}
	if !a.TraceBoot {
		arm()
	}
	var result faultProcessResult
	if a.Operation == "" {
		result = faultSubmitInChild(t, node, a)
	} else {
		run := faultChildOperations[a.Operation]
		require.NotNil(t, run, "unknown child operation %q", a.Operation)
		result = run(t, node, a, transport)
	}
	if result.Error == "" && (a.Route == "" || result.Status == http.StatusOK) {
		_ = node.journal.step(faultSuccess)
	}
	result.Steps = node.journal.disarm()
	result.NetworkError = transport.failure()
	if a.Cut != 0 {
		require.True(t, node.journal.hit, "attempt missed cut %d: %+v", a.Cut, result)
	}
	save(result)
}

func faultSubmitInChild(t *testing.T, node *faultNode, a faultProcessAttempt) faultProcessResult {
	t.Helper()
	if a.Route != "" && a.ARC != "" {
		_, tx, txid, err := transaction.ParseBeef(a.BEEF)
		require.NoError(t, err)
		require.NotNil(t, tx)
		require.NotNil(t, txid)
		// Drive the SDK adapter's best-effort propagation inline through
		// its poster hook. This schedule lets the sweep cut a physical
		// ARC send without racing a background job against journal writes.
		node.rt.overlayBroadcast.SetJournaled(func(id string) bool {
			if id != txid.String() {
				return false
			}
			_, err := node.rt.broadcaster.BroadcastRaw(tx.Bytes())
			require.NoError(t, err, "fixture mempool submit")
			accepted, err := node.rt.broadcaster.BroadcastToARCTxContext(t.Context(), tx)
			require.NoError(t, err, "fixture ARC submit")
			require.True(t, accepted != nil && accepted.Accepted, "fixture ARC reply: %+v", accepted)
			return true
		})
	}
	observe := func(step faultStep, steak *overlay.Steak) {
		if steak == nil {
			return
		}
		for _, watched := range a.Watch {
			if faultAdmitted(*steak, watched.Topic, watched.Index) {
				_ = node.journal.step(step)
				return
			}
		}
	}
	priorAdmission := node.rt.v3Eng.OnAdmission
	node.rt.v3Eng.OnAdmission = func(id *chainhash.Hash, steak *overlay.Steak, beef []byte) {
		if priorAdmission != nil {
			priorAdmission(id, steak, beef)
		}
		observe(faultAdmission, steak)
	}
	onReady := func(steak *overlay.Steak) { observe(faultReady, steak) }
	if a.Route != "" {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			node.handler.ServeHTTP(&faultSuccessWriter{ResponseWriter: w, journal: node.journal}, r)
		})
		return faultProcessResult{Status: faultRequest(t, handler, a.Route, a.BEEF, a.Topics).Status}
	}
	_, err := v3engine.Submit(t.Context(), node.rt.v3Eng,
		overlay.TaggedBEEF{Beef: a.BEEF, Topics: a.Topics}, a.Mode, onReady)
	if err != nil {
		return faultProcessResult{Error: err.Error()}
	}
	return faultProcessResult{}
}

type faultStepTransport struct {
	base     *http.Transport
	journal  *faultJournal
	hosts    []string
	mu       sync.Mutex
	problems []string
}

func (tr *faultStepTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !slices.Contains(tr.hosts, req.URL.Host) {
		err := fmt.Errorf("unexpected outbound fixture request to %s", req.URL.Host)
		tr.noteFailure(err.Error())
		return nil, err
	}
	var kind string
	switch req.URL.Path {
	case "/v1/tx":
		kind = "ARC send"
	case "/submit":
		kind = "SHIP send"
	}
	if kind != "" {
		_ = tr.journal.step(faultStep("before " + kind))
	}
	resp, err := tr.base.RoundTrip(req)
	if err != nil {
		tr.noteFailure(err.Error())
	} else if resp.StatusCode >= 300 {
		tr.noteFailure(fmt.Sprintf("%s returned HTTP %d", req.URL.Path, resp.StatusCode))
	} else if kind != "" {
		_ = tr.journal.step(faultStep("after " + kind))
	}
	return resp, err
}

func (tr *faultStepTransport) noteFailure(problem string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.problems = append(tr.problems, problem)
}

func (tr *faultStepTransport) failure() string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return strings.Join(tr.problems, "; ")
}

type faultSuccessWriter struct {
	http.ResponseWriter
	journal *faultJournal
	status  int
}

func (w *faultSuccessWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *faultSuccessWriter) WriteHeader(status int) {
	w.ResponseWriter.WriteHeader(status)
	if w.status == 0 && status >= 200 {
		w.status = status
		if status < 300 {
			_ = w.journal.step("after HTTP success header")
		}
	}
}

func (w *faultSuccessWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	if err == nil && w.status < 300 {
		_ = w.journal.step("after HTTP success body")
	}
	return n, err
}
