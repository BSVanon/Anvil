package logaddr

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// Each marker is a distinct sink, so one detection cannot satisfy another.
func TestGuardRequestAndUpstreamFixtures(t *testing.T) {
	const source = `package p
import ("encoding/json"; "errors"; "io"; "log"; "log/slog"; "net/http"; "net/url"; "fixture/internal/logaddr"; "fixture/internal/netguard"; "fixture/internal/publicerr")
func fetch(id string) (string, error) { return "", errors.New(id) }
func request(r *http.Request, c *http.Client) {
	slog.Warn("x", "route", r.URL.Path) // want
	slog.Warn("x", "raw", r.URL.RawQuery) // want
	log.Println(r.URL.String()) // want
	log.Println(r.RequestURI) // want
	id := r.PathValue("txid"); log.Println(id) // want
	log.Println(r.URL.Query().Get("addr")) // want
	log.Println(r.FormValue("x")) // want
	log.Println(r.Referer()) // want
	log.Println(r) // want
	u := r.URL; log.Println(u) // want
	body, _ := io.ReadAll(r.Body); slog.Warn("x", "b", body) // want
	var decoded struct { Name string }
	json.NewDecoder(r.Body).Decode(&decoded); log.Println(decoded) // want
	_, err := fetch(r.PathValue("txid")); slog.Warn("x", "error", err) // want
	resp, _ := c.Do(r); b, _ := io.ReadAll(resp.Body); slog.Warn("x", "b", string(b)) // want
	log.Println(r.URL.RawPath, r.URL.Fragment, r.URL.EscapedPath(), r.URL.RequestURI(), r.URL.Redacted()) // want
	log.Println(r.Form, r.PostForm, r.MultipartForm, r.PostFormValue("x")) // want
	log.Println(r.Header.Get("referer")) // want
	log.Println(http.Header.Get(r.Header, "Referer")) // want
	reader, _ := r.MultipartReader(); part, _ := reader.NextPart(); log.Println(part) // want
	file, _, _ := r.FormFile("x"); log.Println(file) // want
	decoder := json.NewDecoder(resp.Body)
	var upstream string
	decoder.Decode(&upstream); log.Println(upstream) // want
	var v struct{ Text string }
	json.Unmarshal(body, &v.Text); log.Println(v) // want
	m := map[string]string{}
	m["x"] = id; log.Println(m) // want
	v.Text = id; log.Println(v) // want
	log.Println(logaddr.Value(r.URL.Path)) // want
	log.Println(http.Request{}) // want
	log.Println(url.URL{}) // want
	log.Println(url.Values{}) // want
	log.Println(resp) // want
	log.Println(r.Pattern, r.Method, r.Proto, r.Host, len(r.URL.Path), r.URL.Path == "/", int(body[0]))
	log.Println(netguard.ErrorClass(err), publicerr.Message(err, "x"), logaddr.Value(r.RemoteAddr))
}
`
	checkGuardFixtureLines(t, source)
}

func TestGuardAcceptsErrorClassFromLeafAndNetguard(t *testing.T) {
	report := scanFixtureReport(t, map[string]string{
		"p/f.go": `package p
import ("errors"; "log/slog"; "net/http"; "fixture/internal/errclass"; "fixture/internal/netguard")
func classify(r *http.Request) {
	err := errors.New(r.URL.Path)
	slog.Warn("leaf", "error_class", errclass.ErrorClass(err))
	slog.Warn("netguard", "error_class", netguard.ErrorClass(err))
}
`,
		"internal/errclass/class.go": "package errclass\nfunc ErrorClass(err error) string { return err.Error() }",
		"internal/netguard/class.go": `package netguard
import "fixture/internal/errclass"
func ErrorClass(err error) string { return errclass.ErrorClass(err) }
`,
	})
	if len(report.findings) != 0 || len(report.unresolved) != 0 {
		t.Fatalf("classified errors have findings %v, unresolved calls %v", report.findings, report.unresolved)
	}
}

func TestGuardSummarizesCalledHelpers(t *testing.T) {
	const source = `package p
import ("log/slog"; "net/http")
func helper(id string) { slog.Debug("x", "id", id) }
func middle(id string) { helper(id) }
type writer interface { Write(string) }
type a struct{}
func (a) Write(id string) { slog.Debug("x", "id", id) } // callee
type b struct{}
func (*b) Write(id string) { slog.Debug("x", "id", id) } // callee
type c struct{ ID string }
func (v c) logID() { helper(v.ID) }
func value(r *http.Request) (string, string) { return r.PathValue("id"), "ok" }
func copyText(s string) string { return s }
func sanitize(s string) string { return "ok" }
func h(r *http.Request, w writer) {
	helper(r.PathValue("a")) // want
	middle(r.PathValue("a")) // want
	w.Write(r.PathValue("a")) // want
	id, fixed := value(r)
	slog.Debug("x", "id", id) // want
	slog.Debug("x", "id", copyText(id)) // want
	(c{ID: id}).logID() // want
	slog.Debug("x", "id", fixed)
	helper(sanitize(id))
	helper("safe")
}
`
	checkGuardFixtureLines(t, source)
}

func TestGuardSummarizesWarnLookupDetails(t *testing.T) {
	const source = `package lookupguard
import "net/http"
func logFixture(r *http.Request) {
	WarnLookup(r.Context(), "fixed")
	WarnLookup(r.Context(), "fixed", "id", r.PathValue("id"))
}
`
	_, current, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(current), "..", "overlay", "lookupguard")
	fixture := filepath.Join(dir, "logaddr_fixture.go")
	pkgs, err := packages.Load(&packages.Config{
		Mode: loadMode, Dir: dir, Overlay: map[string][]byte{fixture: []byte(source)},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || packages.PrintErrors(pkgs) != 0 {
		t.Fatalf("could not load lookupguard for the fixture")
	}
	var lines []int
	for _, f := range scanModule(pkgs, false).findings {
		if f.pos.Filename == fixture {
			lines = append(lines, f.pos.Line)
		}
	}
	if len(lines) != 1 || lines[0] != 5 {
		t.Fatalf("WarnLookup fixture findings at lines %v, want a finding only at the tainted details call on line 5", lines)
	}
}

func checkGuardFixtureLines(t *testing.T, source string) {
	t.Helper()
	want := map[int]bool{}
	callees := map[int]bool{}
	for i, line := range strings.Split(source, "\n") {
		if strings.HasSuffix(line, "// want") {
			want[i+1] = true
		}
		if strings.HasSuffix(line, "// callee") {
			callees[i+1] = false
		}
	}
	seen := map[int]bool{}
	for _, f := range scanFixture(t, map[string]string{
		"p/f.go":                        source,
		"internal/netguard/class.go":    "package netguard\nfunc ErrorClass(err error) string { return err.Error() }",
		"internal/publicerr/message.go": "package publicerr\nfunc Message(err error, fallback string) string { return err.Error() }",
	}) {
		if !want[f.pos.Line] {
			t.Errorf("unexpected finding: %s", f)
		}
		seen[f.pos.Line] = true
		for line := range callees {
			if strings.Contains(f.msg, fmt.Sprintf("%s:%d:", filepath.Join("p", "f.go"), line)) {
				callees[line] = true
			}
		}
	}
	for line := range want {
		if !seen[line] {
			t.Errorf("guard missed line %d", line)
		}
	}
	for line, found := range callees {
		if !found {
			t.Errorf("interface call did not report sink on line %d", line)
		}
	}
}

func TestGuardReportsUnresolvedFieldCall(t *testing.T) {
	const src = `package p
import "net/http"
type fnBox struct { send func(string) }
func h(r *http.Request, box fnBox) { box.send(r.PathValue("id")) }
`
	report := scanFixtureReport(t, map[string]string{"p/f.go": src})
	if len(report.unresolved) != 1 || !strings.Contains(report.unresolved[0].msg, "function-valued field") {
		t.Fatalf("unresolved calls = %v", report.unresolved)
	}
}

func TestGuardReportsOversizedInterface(t *testing.T) {
	var source strings.Builder
	source.WriteString("package p\ntype writer interface { Write(string) }\nfunc h(w writer) { w.Write(\"fixed\") }\n")
	for i := 0; i < 33; i++ {
		fmt.Fprintf(&source, "type writer%d struct{}\nfunc (writer%d) Write(string) {}\n", i, i)
	}
	report := scanFixtureReport(t, map[string]string{"p/f.go": source.String()})
	if len(report.unresolved) != 1 || !strings.Contains(report.unresolved[0].msg, "more than 32") {
		t.Fatalf("unresolved calls = %v", report.unresolved)
	}
}
