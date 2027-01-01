package sitewatch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// AcceptanceWatchDoctorServer lets the external test supply the real API,
// which imports sitewatch, while this fixture drives the private runner seams.
type AcceptanceWatchDoctorServer interface {
	DoctorResults(context.Context) []doctor.Result
	Handler() http.Handler
}

func acceptanceWatchRows(rows []doctor.Result) []doctor.Result {
	rows = slices.DeleteFunc(rows, func(row doctor.Result) bool {
		return row.ID != VersionID && row.ID != doctor.WatchSiteConfigID
	})
	slices.SortFunc(rows, func(a, b doctor.Result) int {
		// Match the runner's order, version followed by config.
		if a.ID == b.ID {
			return 0
		}
		if a.ID == VersionID {
			return -1
		}
		return 1
	})
	return rows
}

func requireWatchSample(t *testing.T, got, want []doctor.Result) {
	t.Helper()
	gotJSON, gotErr := json.Marshal(got)
	wantJSON, wantErr := json.Marshal(want)
	if gotErr != nil || wantErr != nil || string(gotJSON) != string(wantJSON) {
		t.Errorf("watch rows = %s (%v), want %s (%v)", gotJSON, gotErr, wantJSON, wantErr)
	}
}

func RunWatchAcceptanceReaderInterleavings(t *testing.T, newDoctor func(*testing.T, *Runner) AcceptanceWatchDoctorServer) {
	for _, reader := range []string{"doctor", "timer", "worker"} {
		t.Run(reader, func(t *testing.T) {
			f := newWatchAcceptance(t)
			r := f.runner
			f.unreadable = true
			f.run()
			a := f.tip
			key := doctor.AlertKey("site", siteA)
			if err := r.MarkDelivered(VersionID, key, doctor.StatusWarn, 0); err != nil {
				t.Fatal(err)
			}
			if err := r.MarkDelivered(doctor.WatchSiteConfigID, key, doctor.StatusFail, 0); err != nil {
				t.Fatal(err)
			}
			r.cfg.Resolve = func(context.Context, string, int) (content.VersionLocation, error) {
				return content.VersionLocation{}, content.ErrNoVersion
			}
			f.run()
			f.assert(Unavailable, 0, "tracker_error", doctor.StatusSkipped)
			f.configRow("not_observed", 0, 0)
			wantRows := r.DoctorResults()
			var srv AcceptanceWatchDoctorServer
			var reportA1 []doctor.Result
			if reader != "worker" {
				srv = newDoctor(t, r)
				reportA1 = acceptanceWatchRows(srv.DoctorResults(t.Context()))
				if len(reportA1) != 2 {
					t.Fatalf("doctor report at A1 = %+v", reportA1)
				}
			}
			site := r.expected.sites[siteA]
			var advanced bool
			advance := func() {
				t.Helper()
				if advanced {
					return
				}
				advanced = true
				loaded := site.value.Load()
				r.cfg.Resolve = f.resolve
				f.set(2, 1)
				f.run()
				b := site.value.Load()
				if b.Identity.Content == loaded.Identity.Content || b.config.value != "header_dropped" {
					t.Errorf("B publication = %+v", b)
				}
				f.unreadable = false
				f.tip = a
				f.run()
				if ack, err := r.Ack(siteA, a.ContentOutpoint); err != nil || !ack.Durable {
					t.Errorf("ack A2 = %+v, %v", ack, err)
				}
				current := site.value.Load()
				if current.Identity != loaded.Identity || current.obs != loaded.obs+2 ||
					current.Epoch != 2 || current.config.value != "none" {
					t.Errorf("A2 publication = %+v, A1 = %+v", current, loaded)
				}
			}
			checkVersion := func(got doctor.Result) {
				t.Helper()
				if !reflect.DeepEqual(got, wantRows[0]) {
					t.Errorf("loaded version row = %+v, want %+v", got, wantRows[0])
				}
			}

			switch reader {
			case "doctor":
				r.afterConfigLoad = advance
				req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
				req.Header.Set("Authorization", "Bearer test-token")
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				var report struct{ Results []doctor.Result }
				if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("operator doctor response = %d, %v", rec.Code, err)
				}
				r.afterConfigLoad = nil
				requireWatchSample(t, acceptanceWatchRows(report.Results), reportA1)
			case "worker":
				snapshot := r.rowSnapshot
				r.rowSnapshot = func() []Version {
					sample := snapshot()
					advance()
					return sample
				}
				deliver := r.cfg.Deliver
				r.cfg.Deliver = func(ctx context.Context, current func() doctor.Result) {
					deliver(ctx, func() doctor.Result {
						got := current()
						checkVersion(got)
						return got
					})
				}
				r.queueDelivery(siteA, t.Context())
				r.waitForDelivery()
				r.rowSnapshot = snapshot
			case "timer":
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				collections := 0
				f.notifier(func(reportCtx context.Context) []doctor.Result {
					collections++
					if collections == 2 {
						cancel()
						return nil
					}
					sample := acceptanceWatchRows(srv.DoctorResults(reportCtx))
					advance()
					requireWatchSample(t, sample, reportA1)
					return sample
				}).Run(ctx)
				if collections != 2 {
					t.Fatal("timer did not finish its evaluation")
				}
			}
			if !advanced {
				t.Fatal("reader never sampled A1")
			}
			f.posts(f.hook)
			f.assert(Acked, 2, "", doctor.StatusOK)
			f.configRow("none", 2, 0)
			f.timer(doctor.WatchSiteConfigID+"/ok", VersionID+"/ok")
		})
	}
}
