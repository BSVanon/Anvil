package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func (f *selfRestartFixture) node() map[string]json.RawMessage {
	f.t.Helper()
	response := tokenAdminRequest(f.srv, http.MethodGet, "/admin/node", "test-token", "")
	if response.Code != http.StatusOK {
		f.t.Fatalf("GET /admin/node = %d %s", response.Code, response.Body.String())
	}
	var node map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &node); err != nil {
		f.t.Fatal(err)
	}
	return node
}

func (f *selfRestartFixture) scheduledAt() (string, bool) {
	f.t.Helper()
	raw, ok := f.node()["restart_scheduled_at"]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		f.t.Fatal(err)
	}
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		f.t.Fatalf("restart_scheduled_at %q is not RFC 3339", value)
	}
	return value, true
}

func (f *selfRestartFixture) doctorRow() (doctor.Result, bool) {
	f.t.Helper()
	response := tokenAdminRequest(f.srv, http.MethodGet, "/admin/doctor", "test-token", "")
	if response.Code != http.StatusOK {
		f.t.Fatalf("GET /admin/doctor = %d", response.Code)
	}
	var body struct {
		Results []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		f.t.Fatal(err)
	}
	for _, result := range body.Results {
		if result.ID == doctor.RestartScheduledID {
			return result, true
		}
	}
	return doctor.Result{}, false
}

func TestRestartScheduledAtAbsentWhenTheHourIsUnset(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{})
	if _, present := f.scheduledAt(); present {
		t.Fatal("restart_scheduled_at present with no hour set")
	}
	if _, present := f.node()["restart_needed_keys"]; !present {
		t.Fatal("fixture error: restart_needed_keys should be present")
	}
	if _, present := f.doctorRow(); present {
		t.Fatal("doctor row present with no hour set")
	}
}

func TestRestartScheduledAtIsTheNextConfiguredHour(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.at(utc(22, 12, 0))
	if got, _ := f.scheduledAt(); got != "2026-12-23T03:00:00Z" {
		t.Fatalf("at 12:00 the next restart is %q, want 2026-12-23T03:00:00Z", got)
	}
	f.at(utc(22, 1, 0))
	if got, _ := f.scheduledAt(); got != "2026-12-22T03:00:00Z" {
		t.Fatalf("at 01:00 the next restart is %q, want 2026-12-22T03:00:00Z", got)
	}
	f.at(utc(22, 3, 30))
	if got, _ := f.scheduledAt(); got != "2026-12-22T03:00:00Z" {
		t.Fatalf("inside the hour the answer is the hour's start, got %q", got)
	}
	f.at(utc(22, 4, 0))
	if got, _ := f.scheduledAt(); got != "2026-12-23T03:00:00Z" {
		t.Fatalf("once the hour passed unrestarted the answer is tomorrow, got %q", got)
	}
}

func TestRestartScheduledAtAbsentOnceTheRestartClearsTheKeys(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	f.at(utc(23, 3, 5))
	if _, present := f.scheduledAt(); !present {
		t.Fatal("not reported while due")
	}
	if !f.tick() {
		t.Fatal("restart did not run")
	}
	f.awaitRestart()
	f.setKeys() // the new boot has applied the saved settings
	if _, present := f.scheduledAt(); present {
		t.Fatal("still reported after the restart cleared the keys")
	}
	if _, present := f.node()["restart_needed_keys"]; present {
		t.Fatal("restart_needed_keys still present")
	}
	if _, present := f.doctorRow(); present {
		t.Fatal("doctor row still present")
	}
	f.setKeys("content.serve") // a new setting waits: the next run is tomorrow
	if got, _ := f.scheduledAt(); got != "2026-12-24T03:00:00Z" {
		t.Fatalf("after today's restart the next is %q, want 2026-12-24T03:00:00Z", got)
	}
}

func TestDoctorSaysWhenTheNextSelfRestartIsDue(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	row, present := f.doctorRow()
	if !present || row.Status != doctor.StatusOK || row.Fields["due_at"] != "2026-12-23T03:00:00Z" {
		t.Fatalf("doctor row = %+v (present %v)", row, present)
	}
	f.setKeys()
	if _, present := f.doctorRow(); present {
		t.Fatal("doctor row present with nothing waiting")
	}
}

func TestRestartScheduledAtNeverOnPublicStatusOrToOtherCallers(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(3)})
	if _, present := f.scheduledAt(); !present {
		t.Fatal("fixture error: not due")
	}
	public := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(public, httptest.NewRequest(http.MethodGet, "/status", nil))
	if public.Code != http.StatusOK {
		t.Fatalf("GET /status = %d", public.Code)
	}
	for _, leaked := range []string{"restart_scheduled", "restart_needed", "settings_restart_hour"} {
		if strings.Contains(public.Body.String(), leaked) {
			t.Fatalf("public /status shows %q: %s", leaked, public.Body.String())
		}
	}
	wrong := tokenAdminRequest(f.srv, http.MethodGet, "/admin/node", "wrong-token", "")
	if wrong.Code == http.StatusOK || strings.Contains(wrong.Body.String(), "restart_scheduled_at") {
		t.Fatalf("an unauthorized caller got %d %s", wrong.Code, wrong.Body.String())
	}
}

func TestSettingsRestartHourAppliesLiveWithoutARestart(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{})
	f.at(utc(23, 3, 5))
	f.assertNoRestart("no hour is set yet")

	response := tokenAdminRequest(f.srv, http.MethodPatch, "/admin/settings", "test-token", `{"set":{"node.settings_restart_hour":3}}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"applies":"now"`) {
		t.Fatalf("PATCH = %d %s", response.Code, response.Body.String())
	}
	if got, _ := f.scheduledAt(); got != "2026-12-23T03:00:00Z" {
		t.Fatalf("PATCH did not take effect at once, scheduled %q", got)
	}
	response = tokenAdminRequest(f.srv, http.MethodPatch, "/admin/settings", "test-token", `{"unset":["node.settings_restart_hour"]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("PATCH unset = %d %s", response.Code, response.Body.String())
	}
	if _, present := f.scheduledAt(); present {
		t.Fatal("unset did not turn the self-restart off")
	}
}

func TestSettingsRestartHourPatchRefusesOutOfRangeWithAFixedMessage(t *testing.T) {
	if restartHourRefusal != config.ErrSettingsRestartHour.Error() {
		t.Fatalf("the API refusal %q drifted from the config error %q", restartHourRefusal, config.ErrSettingsRestartHour.Error())
	}
	f := newSelfRestartFixture(t, selfRestartOptions{})
	for _, value := range []string{"24", "-1", "99"} {
		response := tokenAdminRequest(f.srv, http.MethodPatch, "/admin/settings", "test-token", `{"set":{"node.settings_restart_hour":`+value+`}}`)
		if response.Code != http.StatusBadRequest ||
			!strings.Contains(response.Body.String(), "node.settings_restart_hour must be a whole number from 0 to 23 (UTC hour)") {
			t.Fatalf("PATCH %s = %d %s", value, response.Code, response.Body.String())
		}
	}
	if hour, set := f.srv.admin.selfRestart.liveHour(); set {
		t.Fatalf("a refused value changed the live hour to %d", hour)
	}
}

func TestSettingsRestartHourSeenByTheOverlayPoll(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{})
	f.srv.PollAdminOperatorKeys() // the first poll after boot
	if _, set := f.srv.admin.selfRestart.liveHour(); set {
		t.Fatal("an unset key read as set")
	}
	// anvil config set writes the overlay and never calls the daemon.
	if _, err := f.store.Set("node.settings_restart_hour", "0", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	f.srv.PollAdminOperatorKeys()
	if hour, set := f.srv.admin.selfRestart.liveHour(); !set || hour != 0 {
		t.Fatalf("after the poll hour = %d set=%v, want 0 (midnight UTC) set", hour, set)
	}
	if _, err := f.store.Set("node.settings_restart_hour", "17", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	f.srv.PollAdminOperatorKeys()
	if hour, _ := f.srv.admin.selfRestart.liveHour(); hour != 17 {
		t.Fatalf("hour = %d, want 17", hour)
	}
	if _, err := f.store.Unset("node.settings_restart_hour", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	f.srv.PollAdminOperatorKeys()
	if _, set := f.srv.admin.selfRestart.liveHour(); set {
		t.Fatal("unset in the overlay did not turn the hour off")
	}
}

func TestSettingsRestartHourBadOverlayKeepsTheLastGoodHour(t *testing.T) {
	f := newSelfRestartFixture(t, selfRestartOptions{hour: hourPtr(5)})
	if _, err := f.store.Set("node.settings_restart_hour", "5", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	f.srv.PollAdminOperatorKeys()
	if hour, set := f.srv.admin.selfRestart.liveHour(); !set || hour != 5 {
		t.Fatalf("good overlay: hour = %d set=%v", hour, set)
	}
	overlay := filepath.Join(f.dataDir, "settings.toml")
	if err := os.WriteFile(overlay, []byte("[node]\nsettings_restart_hour = 99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.srv.PollAdminOperatorKeys()
	if hour, set := f.srv.admin.selfRestart.liveHour(); !set || hour != 5 {
		t.Fatalf("a refused overlay changed the live hour to %d (set %v)", hour, set)
	}
}
