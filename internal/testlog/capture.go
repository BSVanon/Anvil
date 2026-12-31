// Package testlog captures the process log chain in serial tests.
package testlog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/logsetup"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type pipe struct {
	writer *os.File
	done   chan struct{}
	once   sync.Once
	err    error
	text   buffer
}

func openPipe(t *testing.T) *pipe {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &pipe{writer: w, done: make(chan struct{})}
	go func() {
		defer r.Close()
		_, p.err = io.Copy(&p.text, r)
		close(p.done)
	}()
	return p
}

func (p *pipe) close(t *testing.T) {
	t.Helper()
	p.finish()
	if p.err != nil {
		t.Error(p.err)
	}
}

type Output struct {
	Log, Stdout, Stderr   string
	AnvilLog, ExternalLog string
}

type Capture struct {
	chain      sourceWriter
	serial     sync.Mutex
	out, err   *pipe
	stop       func()
	finishOnce sync.Once
}

// OnStart can be installed by TestMain before running any tests.
var OnStart func(testName string)

// Start redirects process globals for serial tests. Finish after requests and workers exit.
// Writers saved before Start and native writes to descriptors 1 and 2 bypass capture.
// G2a's static scan covers the saved-writer case.
func Start(t *testing.T) *Capture {
	t.Helper()
	if OnStart != nil {
		OnStart(t.Name())
	}
	c := new(Capture)
	c.out = openPipe(t)
	t.Cleanup(func() { c.out.close(t) })
	c.err = openPipe(t)
	t.Cleanup(func() { c.err.close(t) })

	oldSlog := slog.Default()
	oldWriter, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	stdoutBefore, stderrBefore := os.Stdout, os.Stderr
	logger, _ := logsetup.New(&c.chain, slog.LevelDebug, 1_000_000)
	logger = slog.New(sourceHandler{Handler: logger.Handler(), serial: &c.serial, writer: &c.chain})
	slog.SetDefault(logger)
	log.SetOutput(goodneighbour.NewStandardLogWriter(logger))
	log.SetFlags(0)
	log.SetPrefix("")
	os.Stdout, os.Stderr = c.out.writer, c.err.writer

	c.stop = func() {
		os.Stdout, os.Stderr = stdoutBefore, stderrBefore
		slog.SetDefault(oldSlog)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	}
	t.Cleanup(func() { c.finishOnce.Do(c.stop) })
	return c
}

// ErrorLog gives a loopback server the same ErrorLog as the daemon.
func (c *Capture) ErrorLog() *log.Logger { return logaddr.ErrorLog() }

// PlantUnscrubbedDependencyRecord gives detectors a positive control in ExternalLog.
func (c *Capture) PlantUnscrubbedDependencyRecord(attrs ...slog.Attr) {
	raw := slog.NewTextHandler(&c.chain, nil)
	DependencyRecord(slog.New(sourceHandler{Handler: raw, serial: &c.serial, writer: &c.chain}), attrs...)
}

func (c *Capture) Finish() Output {
	c.finishOnce.Do(c.stop)
	// Closing the write ends lets the drainers consume the last bytes. The
	// cleanup waits for both drainers even if the calling test fails early.
	c.chain.mu.Lock()
	result := Output{Log: c.chain.log.String(), AnvilLog: c.chain.anvil.String(), ExternalLog: c.chain.external.String()}
	c.chain.mu.Unlock()
	result.Stdout, result.Stderr = c.out.finish(), c.err.finish()
	return result
}

func (p *pipe) finish() string {
	p.once.Do(func() { _ = p.writer.Close() })
	<-p.done
	return p.text.String()
}

type Sentinels struct {
	exact                                                            map[string]string
	byteArrays                                                       map[string]struct{}
	TxID, Path, Query, Form, Referer, Body, Address, Upstream, Panic string
}

func For(row string) Sentinels {
	digest := sha256.Sum256([]byte(row))
	tag := fmt.Sprintf("%x", digest[:6])
	address := make([]byte, 33)
	address[0] = '1'
	const digits = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	for i, b := range digest {
		address[i+1] = digits[int(b)%len(digits)]
	}
	return Sentinels{
		TxID: fmt.Sprintf("%x", digest), Path: "path-" + tag, Query: "query-" + tag,
		Form: "form-" + tag, Referer: "referer-" + tag, Body: "body-" + tag,
		Upstream: "upstream-" + tag, Panic: "panic-" + tag,
		Address: string(address),
	}
}

func (s Sentinels) textKinds() map[string]string {
	return map[string]string{
		"path": s.Path, "query": s.Query, "form": s.Form, "referer": s.Referer,
		"body": s.Body, "address": s.Address, "upstream": s.Upstream, "panic": s.Panic,
	}
}

type TransportFunc func(*http.Request) (*http.Response, error)

func (f TransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// DependencyRecord supplies the pinned engine's source PC for a synthetic
// record. The actual engine and its known logging paths are exercised in API
// tests independently of this WithAttrs probe.
func DependencyRecord(logger *slog.Logger, attrs ...slog.Attr) {
	pc := reflect.ValueOf((*engine.Engine).Lookup).Pointer() + 1
	record := slog.NewRecord(time.Now(), slog.LevelError, "unknown lookup service", pc)
	record.AddAttrs(attrs...)
	_ = logger.Handler().Handle(context.Background(), record)
}
