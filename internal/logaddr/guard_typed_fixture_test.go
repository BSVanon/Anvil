package logaddr

import (
	"strings"
	"testing"
)

func TestLogPrivacyTypedValues(t *testing.T) {
	const src = `package p
import (
	"fmt"
	"log"
	"log/slog"
	"regexp"
	"fixture/internal/clientkey"
	"fixture/internal/logaddr"
	"fixture/internal/netguard"
	"fixture/internal/publicerr"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)
type stored struct {
	err error
	hash chainhash.Hash
	point transaction.Outpoint
}
type storedValuer struct { path string }
func (s storedValuer) LogValue() slog.Value { return slog.AnyValue(pathError(s.path)) }
type rawValuer struct{}
func (rawValuer) LogValue() slog.Value { return slog.AnyValue(fmt.Errorf("path /private/data")) }
type pathError string
func (e pathError) Error() string { return string(e) }
type numberedError int
func (numberedError) Error() string { return "/private/data" }
type fixedValuer struct { err error }
func (v fixedValuer) LogValue() slog.Value { return slog.StringValue(netguard.ErrorClass(v.err)) }
func render(h *chainhash.Hash) string { return h.String() }
func emit(value any) { slog.Debug("helper", "value", value) }
func fromStorage(s stored) {
	slog.Debug("stored record", slog.Any("value", s)) // finding
	log.Printf("stored record %v", s) // finding
	log.Printf("stored point %v", struct{ point transaction.Outpoint }{s.point}) // finding
	slog.Debug("error", "value", s.err) // finding
	slog.Debug("hash", "value", s.hash) // finding
	slog.Debug("hash pointer", "value", &s.hash) // finding
	slog.Debug("outpoint", "value", s.point) // finding
	slog.Debug("outpoint pointer", "value", &s.point) // finding
	slog.Debug("error string", "value", s.err.Error()) // finding
	slog.Debug("outpoint string", "value", s.point.String()) // finding
	log.Printf("formatted hash %s", s.hash) // finding
	log.Printf("formatted outpoint %v", &s.point) // finding
	slog.Debug(fmt.Sprint(s.err)) // finding
	slog.Debug(fmt.Sprintln(s.hash)) // finding
	formatted := fmt.Sprintf("%s", &s.point)
	slog.Debug(formatted) // finding
	slog.Debug(fmt.Sprintf("%v", s.hash)) // finding
	slog.Debug(fmt.Sprintf("%T", s.hash))
	slog.Debug(fmt.Sprintf("%T %v", s.err, "fixed"))
	slog.Debug(fmt.Sprintf("%T %v", s.err, s.hash)) // finding
	slog.Debug(fmt.Sprintf("%%T %v", s.hash)) // finding
	slog.Debug(fmt.Sprintf("%..T", s.err)) // finding
	slog.Debug(regexp.MustCompile("id").ReplaceAllString(s.err.Error(), "")) // finding
	slog.Debug(render(&s.hash)) // finding
	emit(s.err) // finding
	slog.LogAttrs(nil, slog.LevelDebug, "attrs", slog.Any("hash", s.hash)) // finding
	slog.Debug("classified", "code", "read_failed", "error_class", netguard.ErrorClass(s.err))
	slog.Debug("public", "message", publicerr.Message(s.err, "read failed"))
	slog.Debug(logaddr.Value(s.err.Error())) // finding
	slog.Debug(logaddr.Value(clientkey.Key(fmt.Sprintf("failed: %v", s.err)))) // finding
}

func storedDiagnostics(valuer storedValuer, raw rawValuer, fixed fixedValuer, err pathError) {
	slog.Debug("valuer", slog.Any("value", valuer)) // finding
	slog.Debug("raw valuer", slog.Any("value", raw)) // finding
	slog.Debug("fixed valuer", slog.Any("value", fixed))
	slog.Debug("error", "error", err) // finding
	slog.Debug(fmt.Sprintf("%v", numberedError(7))) // finding
}`
	report := scanFixtureReport(t, map[string]string{
		"go.mod": fixtureGoMod + `
require github.com/bsv-blockchain/go-sdk v0.0.0
replace github.com/bsv-blockchain/go-sdk => ./sdk
`,
		"p/f.go":                        src,
		"internal/clientkey/key.go":     "package clientkey\nfunc Key(raw string) string { return raw }",
		"internal/netguard/class.go":    "package netguard\nfunc ErrorClass(err error) string { return err.Error() }",
		"internal/publicerr/message.go": "package publicerr\nfunc Message(err error, fallback string) string { return err.Error() }",
		"sdk/go.mod":                    "module github.com/bsv-blockchain/go-sdk\n\ngo 1.21\n",
		"sdk/chainhash/hash.go":         "package chainhash\ntype Hash [32]byte\nfunc (h Hash) String() string { return \"\" }",
		"sdk/transaction/outpoint.go":   "package transaction\ntype Outpoint struct{}\nfunc (o *Outpoint) String() string { return \"\" }",
	})
	want := make(map[int]bool)
	for i, line := range strings.Split(src, "\n") {
		if strings.HasSuffix(line, "// finding") {
			want[i+1] = true
		}
	}
	for _, f := range report.findings {
		if !strings.HasSuffix(f.pos.Filename, "/p/f.go") || !want[f.pos.Line] ||
			!strings.Contains(f.msg, "private diagnostic") {
			t.Errorf("unexpected finding: %s", f)
		}
		delete(want, f.pos.Line)
	}
	for line := range want {
		t.Errorf("missing finding at fixture line %d", line)
	}
}

func TestLogPrivacyStandardLogWriterSetup(t *testing.T) {
	assertPeerSourceFindings(t, map[string]string{
		"p/f.go": `package p
import ("io"; "log")
type writer struct { err error }
func (w writer) Write([]byte) (int, error) { return 0, w.err }
func output(err error) io.Writer { return writer{err} }
func setup(err error) {
	log.SetOutput(output(err))
	log.Print(err) // want
	log.New(io.Discard, err.Error(), 0) // want
}
`,
	})
}

func TestLogPrivacyRequestContextDoesNotReplaceMetadata(t *testing.T) {
	assertPeerSourceFindings(t, map[string]string{
		"p/f.go": `package p
import ("context"; "log/slog"; "net/http"; "fixture/internal/logaddr")
type key struct{}
func report(r *http.Request, err error) {
	copy := r.WithContext(context.WithValue(r.Context(), key{}, err))
	slog.Warn("route", "pattern", copy.Pattern)
	slog.Warn("remote", logaddr.Args("remote_addr", copy.RemoteAddr)...)
	slog.Warn("forwarded", logaddr.Args("x_forwarded_for", copy.Header.Get("X-Forwarded-For"))...)
	explicit := &http.Request{Pattern: err.Error()}
	slog.Warn("unsafe explicit field", "pattern", explicit.WithContext(r.Context()).Pattern) // want
}
`,
	})
}
