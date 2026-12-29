package logaddr

import (
	"strings"
	"testing"
)

func TestLogGuardFollowsBoundLogCalls(t *testing.T) {
	source := `package sample

import "log/slog"

type callbacks struct {
	first, second, third, unknown func(string, ...any)
}

func forward(msg string, args ...any) { slog.Warn(msg, args...) }

func bind() *callbacks {
	return &callbacks{
		first: slog.Default().Error,
		second: func(msg string, args ...any) { slog.Error(msg, args...) },
		third: forward,
	}
}

func (c *callbacks) emit(err error) {
	c.first("field method", "error", err) // bad
	c.second("field closure", "error", err.Error()) // bad
	c.third("field wrapper", "error", err) // bad
	c.unknown("unresolved", "error", err)
	c.third("fixed", "error_class", "other")
}

func local(err error) {
	var fn func(string, ...any)
	fn = slog.Default().Warn
	alias := fn
	alias("local alias", "error", err) // bad
	wrapper := forward
	wrapper("local wrapper", "error", err) // bad
}
`
	report := scanFixtureReport(t, map[string]string{"sample/sample.go": source})
	lines := strings.Split(source, "\n")
	found := make(map[int]int)
	for _, f := range report.findings {
		found[f.pos.Line]++
	}
	for i, line := range lines {
		want := 0
		if strings.HasSuffix(line, "// bad") {
			want = 1
		}
		if got := found[i+1]; got != want {
			t.Errorf("line %d: got %d findings, want %d: %s", i+1, got, want, line)
		}
	}
	if len(report.unresolved) != 1 || !strings.Contains(lines[report.unresolved[0].pos.Line-1], "c.unknown(") {
		t.Errorf("want only the unbound field call unresolved, got %v", report.unresolved)
	}
}

func TestLogGuardFollowsMethodValueReceiver(t *testing.T) {
	source := `package sample

import (
	"log/slog"
	"net/http"
)

type wrapper struct{ path string }
func (w wrapper) emit() { slog.Warn("wrapper", "path", w.path) }

func emit(r *http.Request) {
	bound := wrapper{r.URL.Path}.emit
	bound() // bad
	fixed := wrapper{"fixed"}.emit
	fixed()
	callbacks := struct{ call func() }{call: wrapper{r.URL.Path}.emit}
	callbacks.call() // bad
	wrapper.emit(wrapper{r.URL.Path}) // bad
	expr := wrapper.emit
	expr(wrapper{r.URL.Path}) // bad
	bind(r.URL.Path) // bad
}

type storedCallback struct{ fire func() }
func bind(path string) storedCallback {
	w := wrapper{path}
	return storedCallback{fire: w.emit}
}
func fire(c storedCallback) { c.fire() }
`
	report := scanFixtureReport(t, map[string]string{"sample/sample.go": source})
	found := make(map[int]int)
	for _, f := range report.findings {
		if f.bits != request {
			t.Errorf("want request text, got %v", f)
		}
		found[f.pos.Line]++
	}
	for i, line := range strings.Split(source, "\n") {
		want := 0
		if strings.HasSuffix(line, "// bad") {
			want = 1
		}
		if got := found[i+1]; got != want {
			t.Errorf("line %d: got %d findings, want %d: %s", i+1, got, want, line)
		}
	}
	if len(report.unresolved) != 0 {
		t.Errorf("want all method calls resolved, got %v", report.unresolved)
	}
}

func TestLogGuardReportsBareFunctionParameter(t *testing.T) {
	source := `package sample

import (
	"log/slog"
	"net/http"
)

func forward(write func(string, ...any), r *http.Request) {
	write("forwarded", "path", r.URL.Path) // unresolved
}

func emit(r *http.Request) {
	forward(slog.Default().Warn, r)
}
`
	report := scanFixtureReport(t, map[string]string{"sample/sample.go": source})
	lines := strings.Split(source, "\n")
	if len(report.unresolved) != 1 || !strings.HasSuffix(lines[report.unresolved[0].pos.Line-1], "// unresolved") {
		t.Errorf("want the bare function parameter call listed as unresolved, got %v", report.unresolved)
	}
}

func TestLogGuardReportsUnresolvedFunctionValues(t *testing.T) {
	const header = `package sample
import ("log/slog"; "net/http")
type wrapper struct{ path string }
func (w wrapper) emit() { slog.Warn("wrapper", "path", w.path) }
`
	for _, tc := range []struct{ name, body string }{
		{"return", `
func bind(r *http.Request) func() { return wrapper{r.URL.Path}.emit }
func emit(r *http.Request) {
	call := bind(r)
	call() // check
	bind(r)() // check
}`},
		{"channel", `
func emit(r *http.Request) {
	queue := make(chan func(), 1)
	queue <- wrapper{r.URL.Path}.emit
	call := <-queue
	call() // check
}`},
		{"map", `
func emit(r *http.Request) {
	calls := map[string]func(){"emit": wrapper{r.URL.Path}.emit}
	call, ok := calls["emit"]
	if ok { call() } // check
	calls["emit"]() // check
}`},
		{"assertion", `
func emit(r *http.Request) {
	var value any = wrapper{r.URL.Path}.emit
	call := value.(func())
	call() // check
}`},
		{"mixed bindings", `
func emit(r *http.Request, useFixed bool) {
	queue := make(chan func(), 1)
	queue <- wrapper{r.URL.Path}.emit
	call := wrapper{"fixed"}.emit
	if !useFixed { call = <-queue }
	alias := call
	alias() // check
}`},
		{"initializer", `
func bind() func() int { return func() int { return http.StatusOK } }
var result = bind()() // check
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := header + tc.body
			report := scanFixtureReport(t, map[string]string{"sample/sample.go": source})
			reported := make(map[int]bool)
			for _, f := range report.findings {
				reported[f.pos.Line] = true
			}
			for _, f := range report.unresolved {
				reported[f.pos.Line] = true
			}
			for i, line := range strings.Split(source, "\n") {
				if want := strings.HasSuffix(line, "// check"); reported[i+1] != want {
					t.Errorf("line %d: reported = %t, want %t: %s", i+1, reported[i+1], want, line)
				}
			}
		})
	}
}
