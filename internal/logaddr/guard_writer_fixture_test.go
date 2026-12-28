package logaddr

import (
	"fmt"
	"strings"
	"testing"
)

func TestLogPrivacyWriterDispatch(t *testing.T) {
	const source = `package p
import ("bytes"; "crypto/sha256"; "io"; "log/slog"; "net/http")

type logWriter struct{}
func (logWriter) Write(p []byte) (int, error) {
	slog.Info(string(p))
	return len(p), nil
}
type embeddedWriter struct{ io.Writer }

func fileOutput(w io.Writer, p []byte) { w.Write(p) }
func passThrough(w io.Writer, p []byte) { fileOutput(w, p) }
func directOutput(w io.Writer, p []byte) { w.Write(p) }
func escapedOutput(w io.Writer, p []byte) { w.Write(p) }
var savedOutput = escapedOutput
func reassignedOutput(w io.Writer, p []byte) {
	w = logWriter{}
	w.Write(p)
}
func redirect(w *io.Writer) { *w = logWriter{} }
func addressOutput(w io.Writer, p []byte) {
	redirect(&w)
	w.Write(p)
}
func rangeOutput(w io.Writer, p []byte) {
	for _, w = range []io.Writer{logWriter{}} {
		w.Write(p)
	}
}
func output(r *http.Request) {
	passThrough(&bytes.Buffer{}, []byte(r.URL.Path))
	io.MultiWriter(&bytes.Buffer{}, sha256.New()).Write([]byte(r.URL.Path))

	directOutput(logWriter{}, []byte(r.URL.Path)) // want
	io.MultiWriter(&bytes.Buffer{}, logWriter{}).Write([]byte(r.URL.Path)) // want
	io.MultiWriter(embeddedWriter{logWriter{}}).Write([]byte(r.URL.Path)) // want
	escapedOutput(&bytes.Buffer{}, []byte(r.URL.Path)) // want
	reassignedOutput(&bytes.Buffer{}, []byte(r.URL.Path)) // want
	addressOutput(&bytes.Buffer{}, []byte(r.URL.Path)) // want
	rangeOutput(&bytes.Buffer{}, []byte(r.URL.Path)) // want
}
`
	got := make(map[int]int)
	for _, f := range scanFixture(t, map[string]string{"p/writer.go": source}) {
		got[f.pos.Line]++
	}
	for index, line := range strings.Split(source, "\n") {
		want := 0
		if strings.HasSuffix(line, "// want") {
			want = 1
		}
		if got[index+1] != want {
			t.Errorf("line %d: got %d findings, want %d: %s", index+1, got[index+1], want, line)
		}
	}
}

func TestLogPrivacyMultiWriterKeepsSinkBesideCappedInterface(t *testing.T) {
	source := `package p
import ("io"; "log/slog"; "net/http")
type logWriter struct{}
func (logWriter) Write(p []byte) (int, error) {
	slog.Info(string(p))
	return len(p), nil
}
type cappedWriter interface { io.Writer; marker() }
func report(r *http.Request, w cappedWriter) {
	io.MultiWriter(logWriter{}, w).Write([]byte(r.URL.Path))
}
`
	for i := range maxImplementations + 1 {
		source += fmt.Sprintf("type writer%d struct { io.Writer }; func (writer%d) marker() {}\n", i, i)
	}
	got := scanFixture(t, map[string]string{"p/writer.go": source})
	if len(got) != 1 || got[0].pos.Line != 10 || got[0].sink.Line != 5 {
		t.Fatalf("expected the known writer's sink beside the capped interface, got %v", got)
	}
}
