package api

import (
	"errors"
	"net/http"
	"time"
)

// The download route outlives the listener's WriteTimeout, which is sized
// for small answers. Each write extends the connection's write deadline by one
// step, so a reader that keeps taking bytes is never cut by the timeout, and
// one that stops for a whole step is. Two bounds keep a slow or stuck reader
// from holding a connection: a minimum average rate once the grace has
// passed, and a hard limit on the whole download. They are variables so tests
// can shrink them.
var (
	cdnWriteStep   = 30 * time.Second
	cdnRateGrace   = time.Minute
	cdnMinRate     = float64(16 << 10) // bytes per second, averaged over the download
	cdnMaxDuration = 6 * time.Hour
)

var (
	errCDNTooSlow = errors.New("download reader is too slow")
	errCDNTooLong = errors.New("download exceeded the time limit")
)

// cdnDeadlineWriter extends the write deadline before every write. It hides
// ReadFrom on purpose: a single sendfile call could not extend the deadline,
// so the copy goes through Write in chunks.
type cdnDeadlineWriter struct {
	w     http.ResponseWriter
	rc    *http.ResponseController
	start time.Time
	now   func() time.Time
	n     int64
}

func newCDNDeadlineWriter(w http.ResponseWriter) *cdnDeadlineWriter {
	return &cdnDeadlineWriter{w: w, rc: http.NewResponseController(w), start: time.Now(), now: time.Now}
}

func (d *cdnDeadlineWriter) Header() http.Header         { return d.w.Header() }
func (d *cdnDeadlineWriter) WriteHeader(status int)      { d.w.WriteHeader(status) }
func (d *cdnDeadlineWriter) Unwrap() http.ResponseWriter { return d.w }

func (d *cdnDeadlineWriter) Write(p []byte) (int, error) {
	now := d.now()
	elapsed := now.Sub(d.start)
	if elapsed >= cdnMaxDuration {
		return 0, errCDNTooLong
	}
	if elapsed > cdnRateGrace && float64(d.n) < cdnMinRate*elapsed.Seconds() {
		return 0, errCDNTooSlow
	}
	deadline := now.Add(cdnWriteStep)
	if limit := d.start.Add(cdnMaxDuration); deadline.After(limit) {
		deadline = limit
	}
	_ = d.rc.SetWriteDeadline(deadline) // unsupported on a recorder: no listener timeout to extend
	n, err := d.w.Write(p)
	d.n += int64(n)
	return n, err
}
