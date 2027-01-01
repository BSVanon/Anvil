// Package opsalert tells an operator when a node is in trouble while no admin
// browser is open. It has one generic, operator-only feature, off by default:
// an alert webhook posted when a doctor row changes state. It knows nothing
// about what apps send. It reads the node's one doctor collection and sends
// nothing beyond the fixed body documented in docs/operator/settings.md. A
// dead server is caught by the node's monitor heartbeat (monitor.ping_url),
// not here.
//
// The configured URL is a secret. No code here puts it in a log line, an
// error or a doctor row; a failure is reported as a fixed code only.
package opsalert

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	// RequestTimeout bounds every webhook POST.
	RequestTimeout = 10 * time.Second
	// MaxResponseBytes bounds how much of an answer is read before it is dropped.
	MaxResponseBytes = 4 << 10
	// AlertMinInterval is the least time between two webhook POSTs for one row.
	AlertMinInterval = 15 * time.Minute
	// EvalInterval is how often the doctor rows are evaluated for the webhook.
	// A pass runs the node's whole doctor collection, which makes outbound
	// checks (release, ARC policy, chain info, seed probes, DNS, peers), so it
	// is not run oftener than a row may post. Only the first pass after boot
	// comes sooner, at BootEvalDelay.
	EvalInterval = AlertMinInterval
	// BootEvalDelay is the wait before the first pass after boot, long enough
	// for the boot rows to settle.
	BootEvalDelay = time.Minute
	// collectTimeout bounds one doctor collection.
	collectTimeout = 30 * time.Second
	// maxPostsPerPass bounds the POSTs one evaluation pass makes.
	maxPostsPerPass = 20
	// opsRowPrefix marks this package's own doctor rows. They never count as
	// a failing row and never raise an alert: a broken monitor must not look
	// like a broken node.
	opsRowPrefix = "ops."
)

// Config is the validated [ops] configuration plus the node name.
type Config struct {
	WebhookURL string
	NodeName   string
	// Label is the private alert label (ops.alert_label). It is carried in the
	// webhook body only, and only while set.
	Label string

	// MinInterval and EvalInterval default to AlertMinInterval and EvalInterval.
	// The first pass comes after the lesser of EvalInterval and BootEvalDelay.
	MinInterval  time.Duration
	EvalInterval time.Duration
}

// Report returns the node's current doctor rows. It is the same collection
// GET /admin/doctor serves.
type Report func(context.Context) []doctor.Result

// Option adjusts a Notifier.
type Option func(*Notifier)

// DeliveryStore supplies the last durable delivery for a keyed row. A read
// error returns ok=false. MarkDelivered is called only after a 2xx POST.
// The store owns write retry and any persistence warning in the producer row.
type DeliveryStore interface {
	Delivered(id, key string) (status doctor.Status, epoch uint64, ok bool)
	MarkDelivered(id, key string, status doctor.Status, epoch uint64) error
}

// DeliveryReceipt is the last recorded POST for a keyed subject.
type DeliveryReceipt struct {
	ID, Key string
	Status  doctor.Status
	Epoch   uint64
}

// DeliveryReceiptLister optionally lists durable receipts for a row ID. An
// empty ID lists all receipts, including IDs absent from the current report.
type DeliveryReceiptLister interface {
	DeliveryReceipts(id string) []DeliveryReceipt
}

// WithDeliveryStore enables restart-aware delivery for keyed doctor rows.
func WithDeliveryStore(store DeliveryStore) Option { return func(n *Notifier) { n.store = store } }

// WithClock replaces the time source.
func WithClock(now func() time.Time) Option { return func(n *Notifier) { n.now = now } }

// WithLogf replaces the logger.
func WithLogf(logf func(string, ...any)) Option { return func(n *Notifier) { n.logf = logf } }

// Notifier runs the alert webhook.
type Notifier struct {
	cfg    Config
	report Report
	client *http.Client
	now    func() time.Time
	logf   func(string, ...any)
	store  DeliveryStore

	mu       sync.Mutex
	failures map[string]string // row id -> fixed code of its latest failed POST; guarded by mu
	// testFailure is the fixed code of the latest failed test POST, until a later
	// POST of any kind (test or real) is attempted; guarded by mu.
	testFailure string

	evalMu   sync.Mutex           // serializes timer and producer evaluations
	rows     map[string]*rowState // guarded by evalMu
	resumeID string               // next subject after a capped timer pass
}

// New builds a notifier. Its outbound client is a netguard Trusted client, the
// kind the node uses for every other operator-configured URL (the monitor
// heartbeat, header fallback peers, side-car upstreams): the operator chose the
// destination, and net.proxy_mode still applies. Redirects are never followed,
// so a token URL is only ever sent where the operator wrote it.
func New(cfg Config, report Report, options ...Option) *Notifier {
	if cfg.MinInterval <= 0 {
		cfg.MinInterval = AlertMinInterval
	}
	if cfg.EvalInterval <= 0 {
		cfg.EvalInterval = EvalInterval
	}
	n := &Notifier{cfg: cfg, report: report, now: time.Now, logf: log.Printf, rows: make(map[string]*rowState), failures: make(map[string]string)}
	for _, option := range options {
		option(n)
	}
	n.client = netguard.TrustedClient(netguard.TimeoutOptions(RequestTimeout))
	n.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return n
}

// Enabled reports whether the alert webhook is configured.
func (n *Notifier) Enabled() bool { return n != nil && n.cfg.WebhookURL != "" }

// Run evaluates the doctor rows on the configured timer and returns when ctx
// ends. It does nothing while no webhook URL is set.
func (n *Notifier) Run(ctx context.Context) {
	if n.cfg.WebhookURL != "" {
		first := min(n.cfg.EvalInterval, BootEvalDelay)
		n.loop(ctx, first, n.cfg.EvalInterval, n.webhookOnce)
	}
}

// loop runs step after first, then after each interval, never at once: a
// booting node's rows have not settled, and an alert from that moment would
// be noise.
func (n *Notifier) loop(ctx context.Context, first, every time.Duration, step func(context.Context)) {
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			step(ctx)
			timer.Reset(every)
		}
	}
}

// collect reads the doctor rows once, without this package's own rows. A
// failed collection reports false and the step is skipped.
func (n *Notifier) collect(ctx context.Context) (rows []doctor.Result, ok bool) {
	defer func() {
		if recover() != nil {
			rows, ok = nil, false
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, collectTimeout)
	defer cancel()
	for _, row := range n.report(ctx) {
		if !strings.HasPrefix(row.ID, opsRowPrefix) {
			rows = append(rows, row)
		}
	}
	return rows, ctx.Err() == nil
}

// send makes one request and returns "" on a 2xx answer, otherwise a fixed
// code from doctor.OpsErrorCodes (or "canceled" when ctx ended). Nothing it
// returns names the destination.
func (n *Notifier) send(ctx context.Context, method, target string, body []byte) string {
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return "other"
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := n.client.Do(request)
	if err != nil {
		return errorCode(err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, MaxResponseBytes))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return "status"
	}
	return ""
}

// ResultCode is the fixed code for the outcome of one outbound request: "" for
// a 2xx answer, "status" for any other answer, otherwise the transport error's
// class (or "canceled"). It is the same set as the doctor row's last_error.
func ResultCode(status int, err error) string {
	switch {
	case err != nil:
		return errorCode(err)
	case status < 200 || status > 299:
		return "status"
	}
	return ""
}

func errorCode(err error) string {
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	class := netguard.ErrorClass(err)
	for _, code := range doctor.OpsErrorCodes {
		if class == code {
			return class
		}
	}
	return "other"
}

// record stores the outcome of one row's latest POST and logs, by fixed text
// only, when delivery as a whole starts or stops failing. A canceled attempt is
// a shutdown, not a failure.
func (n *Notifier) record(id, code string) {
	if code == "canceled" {
		return
	}
	n.mu.Lock()
	n.testFailure = "" // a real attempt is newer than any test
	wasFailing := len(n.failures) > 0
	if code == "" {
		delete(n.failures, id)
	} else {
		n.failures[id] = code
	}
	isFailing := len(n.failures) > 0
	n.mu.Unlock()
	switch {
	case !wasFailing && isFailing:
		n.logf("ops: alert webhook delivery failing (%s)", code)
	case wasFailing && !isFailing:
		n.logf("ops: alert webhook delivery recovered")
	}
}

// settled forgets a row's failed POST once nothing is pending for it: the row
// is back to the status the operator last received.
func (n *Notifier) settled(id string) {
	n.mu.Lock()
	delete(n.failures, id)
	n.mu.Unlock()
}

// failureCode is the fixed code of the latest failed test POST, else of the
// first failing row by id, or "" while every pending notification is delivered
// and no test failed. The caller holds mu.
func (n *Notifier) failureCode() string {
	if n.testFailure != "" {
		return n.testFailure
	}
	first := ""
	for id := range n.failures {
		if first == "" || id < first {
			first = id
		}
	}
	return n.failures[first]
}

// DoctorResults returns the webhook row, or nothing while no webhook URL is
// configured, so a node without the key reports exactly as before.
func (n *Notifier) DoctorResults() []doctor.Result {
	if !n.Enabled() {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return []doctor.Result{featureResult(doctor.OpsAlertWebhookID, n.cfg.WebhookURL != "", n.failureCode())}
}

func featureResult(id string, configured bool, lastError string) doctor.Result {
	switch {
	case !configured:
		return doctor.Result{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured,
			Fields: map[string]any{"state": doctor.OpsStateOff}}
	case lastError != "":
		return doctor.Result{ID: id, Status: doctor.StatusWarn,
			Fields: map[string]any{"state": doctor.OpsStateFailing, "last_error": lastError}}
	}
	return doctor.Result{ID: id, Status: doctor.StatusOK, Fields: map[string]any{"state": doctor.OpsStateOK}}
}
