package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
)

func setCDNDeadlineBounds(t *testing.T, step, grace time.Duration, minRate float64, max time.Duration) {
	t.Helper()
	oldStep, oldGrace, oldRate, oldMax := cdnWriteStep, cdnRateGrace, cdnMinRate, cdnMaxDuration
	cdnWriteStep, cdnRateGrace, cdnMinRate, cdnMaxDuration = step, grace, minRate, max
	t.Cleanup(func() { cdnWriteStep, cdnRateGrace, cdnMinRate, cdnMaxDuration = oldStep, oldGrace, oldRate, oldMax })
}

// A download bigger than one write timeout's worth, read slowly but steadily,
// is served whole: each write extends the deadline.
func TestCDNLargeDownloadOutlivesListenerWriteTimeout(t *testing.T) {
	setCDNDeadlineBounds(t, 2*time.Second, time.Minute, 1, time.Hour)
	const size = 12 << 20
	store, _ := newStorageTestStore(t, func(o *storage.Options) {
		o.MaxBytes, o.MaxObjectBytes = 4*size, 2*size
	})
	srv := testServer(t)
	srv.SetStorage(store, store.Options())
	data := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	obj := putStorageFile(t, store, "02aa", "application/octet-stream", data, 60)

	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Config.WriteTimeout = 300 * time.Millisecond
	ts.Start()
	defer ts.Close()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetReadBuffer(32 << 10) // keep the sender blocked so the timeout matters
		}
		return conn, err
	}}}
	resp, err := client.Get(ts.URL + "/cdn/" + obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 512<<10)
	var total, sinceNap int
	started := time.Now()
	for {
		n, err := resp.Body.Read(buf)
		total += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("download cut after %d of %d bytes (%v in): %v", total, size, time.Since(started), err)
		}
		sinceNap += n
		if sinceNap >= 512<<10 {
			sinceNap = 0
			time.Sleep(50 * time.Millisecond)
		}
	}
	if total != size {
		t.Fatalf("got %d bytes, want %d", total, size)
	}
	if time.Since(started) < 2*ts.Config.WriteTimeout {
		t.Fatalf("download took %v, shorter than the write timeout allows: the test proves nothing", time.Since(started))
	}
}

// cdnDeadlineRecorder is a response writer that records the write deadlines set
// through http.ResponseController.
type cdnDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *cdnDeadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

// Each write sets a deadline one step ahead, never past the hard limit.
func TestCDNDeadlineWriterStepsAndHardLimit(t *testing.T) {
	setCDNDeadlineBounds(t, 30*time.Second, time.Minute, 0, 10*time.Minute)
	rec := &cdnDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	start := time.Unix(1_800_000_000, 0)
	now := start
	w := newCDNDeadlineWriter(rec)
	w.start, w.now = start, func() time.Time { return now }

	if _, err := w.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if got := rec.deadlines[0]; !got.Equal(start.Add(30 * time.Second)) {
		t.Fatalf("first deadline = %v, want one step ahead", got.Sub(start))
	}
	now = start.Add(9*time.Minute + 50*time.Second)
	if _, err := w.Write(bytes.Repeat([]byte("x"), 1<<20)); err != nil {
		t.Fatal(err)
	}
	if got := rec.deadlines[1]; !got.Equal(start.Add(10 * time.Minute)) {
		t.Fatalf("deadline near the limit = %v, want clamped to the hard limit", got.Sub(start))
	}
	now = start.Add(10 * time.Minute)
	if _, err := w.Write([]byte("late")); !errors.Is(err, errCDNTooLong) {
		t.Fatalf("write past the hard limit = %v, want errCDNTooLong", err)
	}
}

// A reader under the minimum average rate is cut once the grace has passed;
// one over it is not.
func TestCDNDeadlineWriterCutsSlowReader(t *testing.T) {
	setCDNDeadlineBounds(t, 30*time.Second, time.Minute, 1000, time.Hour)
	start := time.Unix(1_800_000_000, 0)
	slow := newCDNDeadlineWriter(httptest.NewRecorder())
	now := start
	slow.start, slow.now = start, func() time.Time { return now }
	if _, err := slow.Write(bytes.Repeat([]byte("x"), 1000)); err != nil {
		t.Fatal(err)
	}
	now = start.Add(2 * time.Minute) // 1000 bytes in 120 s: about 8 B/s
	if _, err := slow.Write([]byte("more")); !errors.Is(err, errCDNTooSlow) {
		t.Fatalf("slow reader write = %v, want errCDNTooSlow", err)
	}

	now = start
	fast := newCDNDeadlineWriter(httptest.NewRecorder())
	fast.start, fast.now = start, func() time.Time { return now }
	if _, err := fast.Write(bytes.Repeat([]byte("x"), 500_000)); err != nil {
		t.Fatal(err)
	}
	now = start.Add(2 * time.Minute) // 500 kB in 120 s: over the floor
	if _, err := fast.Write([]byte("more")); err != nil {
		t.Fatalf("reader over the floor was cut: %v", err)
	}
}

// storageListAnswer carries the truncated flag with the canon fields.
func TestStorageListAnswerReportsTruncation(t *testing.T) {
	answer, err := storageListAnswer([]storage.Object{{Hash: strings.Repeat("ab", 32), Expiry: 5}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if answer["status"] != "success" || answer["truncated"] != true {
		t.Fatalf("answer = %v", answer)
	}
	if uploads, ok := answer["uploads"].([]storageListedUpload); !ok || len(uploads) != 1 || uploads[0].ExpiryTime != 5 {
		t.Fatalf("uploads = %v", answer["uploads"])
	}
}

// The settings API says why a storage write was refused, not only which keys.
func TestAdminSettingsRefusalNamesTheStorageReason(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	store.WithWriteCheck(storage.SettingsWriteCheck)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	t.Cleanup(srv.Close)
	huge := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"node.public_url":"https://node.invalid","storage.enabled":true,"storage.max_bytes":562949953421312}}`)
	if huge.Code != http.StatusBadRequest || !strings.Contains(huge.Body.String(), "more than this disk can hold") {
		t.Fatalf("refusal = %d %s, want the disk reason", huge.Code, huge.Body.String())
	}
}
