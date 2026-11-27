package gateway

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// indexContent is a contentFetcher safe to change while an index scans it
// in the background: HTML inscriptions referencing each other, every fetch
// counted, and, while hold is set, every fetch held until hold closes.
type indexContent struct {
	mu    sync.Mutex
	nodes map[string]string
	hold  chan struct{}
	calls atomic.Int64
}

func newIndexContent() *indexContent { return &indexContent{nodes: map[string]string{}} }

func (c *indexContent) set(outpoint, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nodes[outpoint] = body
}

func (c *indexContent) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	c.calls.Add(1)
	c.mu.Lock()
	hold := c.hold
	c.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	op := txid + "_" + strconv.Itoa(vout)
	c.mu.Lock()
	body, ok := c.nodes[op]
	c.mu.Unlock()
	if !ok {
		return nil, "", fmt.Errorf("no inscription at %s", op)
	}
	return []byte(body), "text/html", nil
}

// app makes origin an HTML page referencing each of files, each a file of
// its own that references nothing: the shape of a web app whose page
// references six other inscriptions.
func app(c *indexContent, origin string, files ...string) {
	var b strings.Builder
	b.WriteString("<html>")
	for _, f := range files {
		b.WriteString(`<script src="` + ref(f) + `"></script>`)
		c.set(f, "file "+f)
	}
	b.WriteString("</html>")
	c.set(origin, b.String())
}

// indexVersions is a Versions with a history, as the node's tracker is,
// whose chains a test extends while an index runs.
type indexVersions struct {
	mu     sync.Mutex
	chains map[string][]string // origin -> its versions, the origin first
}

func (v *indexVersions) Latest(origin string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if c := v.chains[origin]; len(c) > 0 {
		return c[len(c)-1], nil
	}
	return origin, nil
}

func (v *indexVersions) At(origin string, seq int) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if c := v.chains[origin]; seq < len(c) {
		return c[seq], nil
	}
	return "", fmt.Errorf("no version %d", seq)
}

func (v *indexVersions) History(origin string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.chains[origin]...)
}

func (v *indexVersions) extend(origin, version string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.chains[origin] = append(v.chains[origin], version)
}

// rollback replaces origin's whole chain with chain, as a real rollback
// does: ordtrack's rollbackLocked (internal/ordtrack/chain.go) deletes
// the rolled-back links from its store outright, so History(origin)
// comes back shorter, or carrying different outpoints at the same
// positions, rather than merely stale.
func (v *indexVersions) rollback(origin string, chain []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.chains[origin] = append([]string(nil), chain...)
}

// testClock is a clock a test moves by hand.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// logBuffer collects an index's log lines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newTestIndex builds an index over c and v with fast cadences; tune, when
// set, adjusts its config first.
func newTestIndex(t *testing.T, c contentFetcher, v Versions, tune func(*ScopeIndexConfig)) (*ScopeIndex, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	cfg := ScopeIndexConfig{
		Content: c, Versions: v, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		tick: 5 * time.Millisecond, versionPoll: 5 * time.Millisecond, wakeGap: time.Millisecond,
	}
	if tune != nil {
		tune(&cfg)
	}
	return NewScopeIndex(cfg), logs
}

// runTestIndex lists origins and runs x until the test ends.
func runTestIndex(t *testing.T, x *ScopeIndex, origins []string) {
	t.Helper()
	x.SetOrigins(origins)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); x.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func startIndex(t *testing.T, c contentFetcher, v Versions, origins []string, tune func(*ScopeIndexConfig)) (*ScopeIndex, *logBuffer) {
	t.Helper()
	x, logs := newTestIndex(t, c, v, tune)
	runTestIndex(t, x, origins)
	return x, logs
}

func waitIndex(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
