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
func render(h *chainhash.Hash) string { return h.String() }
func emit(value any) { slog.Debug("helper", "value", value) }
func fromStorage(s stored) {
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
	slog.Debug(regexp.MustCompile("id").ReplaceAllString(s.err.Error(), "")) // finding
	slog.Debug(render(&s.hash)) // finding
	emit(s.err) // finding
	slog.LogAttrs(nil, slog.LevelDebug, "attrs", slog.Any("hash", s.hash)) // finding
	slog.Debug("classified", "code", "read_failed", "error_class", netguard.ErrorClass(s.err))
	slog.Debug("public", "message", publicerr.Message(s.err, "read failed"))
}`
	report := scanFixtureReport(t, map[string]string{
		"go.mod": fixtureGoMod + `
require github.com/bsv-blockchain/go-sdk v0.0.0
replace github.com/bsv-blockchain/go-sdk => ./sdk
`,
		"p/f.go":                        src,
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
