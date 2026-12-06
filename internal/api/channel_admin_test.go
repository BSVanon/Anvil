package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/doctor"
)

const channelAdminToken = "channel-admin-test-token"

// channelAdminFixture is the paid fixture with an operator token and a
// scheduler, so the admin routes can close through the scheduler path.
func channelAdminFixture(t *testing.T) (*channelPaidFixture, *countingCloseRelay) {
	t.Helper()
	f := newChannelPaidFixture(t)
	f.srv.authToken = channelAdminToken
	relay := &countingCloseRelay{}
	channels.NewScheduler(f.service, relay, channels.SchedulerOptions{Logger: slog.New(slog.NewTextHandler(discardWriter{}, nil))})
	return f, relay
}

func channelAdminRequest(t *testing.T, srv *Server, method, target, token string) (int, map[string]any, string) {
	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	w := storageRequest(t, srv, method, target, "", headers)
	var value map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &value)
	return w.Code, value, w.Body.String()
}

// CH2-F: the admin channel routes are operator-only; the list and the record
// are metadata without keys, signatures or BEEFs; close goes through the
// scheduler path before the answer; return sets the operator's mark.
func TestAdminChannelRoutesAreOperatorOnlyMetadataAndActions(t *testing.T) {
	f, relay := channelAdminFixture(t)
	base := "/admin/channels"
	for _, target := range []string{base, base + "/" + f.channelID} {
		if code, _, body := channelAdminRequest(t, f.srv, http.MethodGet, target, ""); code != http.StatusUnauthorized || strings.Contains(body, f.channelID) {
			t.Fatalf("anonymous GET %s = %d %s", target, code, body)
		}
		if code, _, _ := channelAdminRequest(t, f.srv, http.MethodGet, target, "wrong-token"); code != http.StatusUnauthorized {
			t.Fatalf("wrong token GET %s = %d", target, code)
		}
	}
	for _, action := range []string{"close", "return"} {
		if code, _, _ := channelAdminRequest(t, f.srv, http.MethodPost, base+"/"+f.channelID+"/"+action, ""); code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s = %d", action, code)
		}
	}
	code, list, body := channelAdminRequest(t, f.srv, http.MethodGet, base+"?limit=10", channelAdminToken)
	items, _ := list["channels"].([]any)
	if code != http.StatusOK || len(items) != 1 || list["total"] != float64(1) || list["next"] != "" {
		t.Fatalf("list = %d %s", code, body)
	}
	for _, leak := range []string{"payerKey", "nodeKey", "Beef", "Sig", "closeTx\"", "wif"} {
		if strings.Contains(body, leak) {
			t.Fatalf("list leaks %s: %s", leak, body)
		}
	}
	item := items[0].(map[string]any)
	record, _ := f.store.Get(f.channelID)
	if item["channelId"] != f.channelID || item["payerIdentityKey"] != record.PayerIdentityKey || item["state"] != channels.StateActive || item["depositValue"] != float64(10_000) {
		t.Fatalf("list item = %v", item)
	}
	if f.update(1, 1_000, nil).Code != http.StatusOK {
		t.Fatal("update 1 was not served")
	}
	code, one, body := channelAdminRequest(t, f.srv, http.MethodGet, base+"/"+f.channelID, channelAdminToken)
	if code != http.StatusOK || one["lastSeq"] != float64(1) || one["lastAmount"] != float64(1_000) || strings.Contains(body, "latestSig") {
		t.Fatalf("show = %d %s", code, body)
	}
	if code, _, body := channelAdminRequest(t, f.srv, http.MethodGet, base+"/"+strings.Repeat("00", 32), channelAdminToken); code != http.StatusNotFound || body != "{\"error\":\"unknown-channel\"}\n" {
		t.Fatalf("show unknown = %d %s", code, body)
	}
	if code, _, body := channelAdminRequest(t, f.srv, http.MethodGet, base+"/not-hex", channelAdminToken); code != http.StatusBadRequest || body != "{\"error\":\"malformed\"}\n" {
		t.Fatalf("show malformed = %d %s", code, body)
	}

	code, closed, body := channelAdminRequest(t, f.srv, http.MethodPost, base+"/"+f.channelID+"/close", channelAdminToken)
	record, _ = f.store.Get(f.channelID)
	if code != http.StatusOK || closed["state"] != channels.StateClosing || closed["txid"] != record.CloseTxID || relay.sent.Load() != 1 || record.CloseBroadcastHeight == 0 {
		t.Fatalf("close = %d %s; record %s %s, %d broadcasts", code, body, record.State, record.CloseTxID, relay.sent.Load())
	}
	// The operator's close broadcasts the split for the latest accepted amount
	// (1_000 to N, the change to P), not any other amount (CH2-C4).
	assertBroadcastSplit(t, relay.first(t), record, 1_000)
	if code, _, body := channelAdminRequest(t, f.srv, http.MethodPost, base+"/"+f.channelID+"/return", channelAdminToken); code != http.StatusConflict || body != "{\"error\":\"closed\"}\n" {
		t.Fatalf("return after close = %d %s", code, body)
	}
	if f.update(2, 2_000, nil).Code != http.StatusPaymentRequired {
		t.Fatal("an update after the operator's close was paid")
	}
}

// return marks an active channel (Q2): the scheduler leaves it alone and the
// record shows the mark; a channel with no update is nothing-to-close.
func TestAdminChannelReturnMarksTheChannel(t *testing.T) {
	f, relay := channelAdminFixture(t)
	target := "/admin/channels/" + f.channelID
	if code, _, body := channelAdminRequest(t, f.srv, http.MethodPost, target+"/close", channelAdminToken); code != http.StatusConflict || body != "{\"error\":\"nothing-to-close\"}\n" {
		t.Fatalf("close with no update = %d %s", code, body)
	}
	if f.update(1, 1_000, nil).Code != http.StatusOK {
		t.Fatal("update 1 was not served")
	}
	code, marked, body := channelAdminRequest(t, f.srv, http.MethodPost, target+"/return", channelAdminToken)
	if code != http.StatusOK || marked["returnMarked"] != true || marked["state"] != channels.StateActive {
		t.Fatalf("return = %d %s", code, body)
	}
	if code, _, body := channelAdminRequest(t, f.srv, http.MethodPost, target+"/return", channelAdminToken); code != http.StatusOK || strings.Contains(body, "\"returnMarked\":false") {
		t.Fatalf("return replay = %d %s", code, body)
	}
	if code, _, _ := channelAdminRequest(t, f.srv, http.MethodGet, target, channelAdminToken); code != http.StatusOK || relay.sent.Load() != 0 {
		t.Fatalf("marked channel: %d, %d broadcasts", code, relay.sent.Load())
	}
	if code, _, body := channelAdminRequest(t, f.srv, http.MethodPost, "/admin/channels/"+strings.Repeat("00", 32)+"/return", channelAdminToken); code != http.StatusNotFound || body != "{\"error\":\"unknown-channel\"}\n" {
		t.Fatalf("return unknown = %d %s", code, body)
	}
}

// The doctor's channels rows reach /admin/doctor with their counts, and the
// operator's /stats carries the scheduler counts; the public /stats does not.
func TestAdminDoctorAndStatsCarryChannelCounts(t *testing.T) {
	plain := testServerWithConfig(t, nil)
	if results := plain.adminDoctorChannelResults(t.Context()); results != nil {
		t.Fatalf("channels off: %+v, want none", results)
	}
	f, _ := channelAdminFixture(t)
	if f.update(1, 1_000, nil).Code != http.StatusOK {
		t.Fatal("update 1 was not served")
	}
	record, _ := f.store.Get(f.channelID)
	f.chain.height = record.CloseDueHeight
	w := storageRequest(t, f.srv, http.MethodGet, "/admin/doctor", "", map[string]string{"Authorization": "Bearer " + channelAdminToken})
	var report struct {
		Results []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || w.Code != http.StatusOK {
		t.Fatalf("doctor = %d %s (%v)", w.Code, w.Body.String(), err)
	}
	for id, want := range map[string]doctor.Status{
		"channels.scheduler": doctor.StatusWarn, "channels.overdue": doctor.StatusWarn, "channels.near_lock": doctor.StatusOK,
		"channels.write_uncertain": doctor.StatusOK, "channels.stale_tip": doctor.StatusOK, "channels.terminal": doctor.StatusOK, "channels.recheck": doctor.StatusOK, "channels.earnings_refused": doctor.StatusOK,
	} {
		result := doctorResultByID(t, report.Results, id)
		if result.Status != want || result.Section != "channels" {
			t.Fatalf("%s = %+v, want %s", id, result, want)
		}
	}
	if overdue := doctorResultByID(t, report.Results, "channels.overdue"); overdue.Fields["count"] != float64(1) {
		t.Fatalf("overdue fields = %v", overdue.Fields)
	}
	if recheck := doctorResultByID(t, report.Results, "channels.recheck"); recheck.Fields["count"] != float64(0) || recheck.Fields["with_update"] != float64(0) {
		t.Fatalf("recheck fields = %v", recheck.Fields)
	}
	// /stats needs the header store the paid fixture lacks: a full test server
	// sharing the same channel service.
	statsSrv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.AuthToken = channelAdminToken })
	statsSrv.SetChannels(f.service)
	code, stats, body := channelAdminRequest(t, statsSrv, http.MethodGet, "/stats", channelAdminToken)
	section, _ := stats["channels"].(map[string]any)
	if code != http.StatusOK || section == nil || section["overdue"] != float64(1) || section["channels"] != float64(1) {
		t.Fatalf("operator stats = %d %s", code, body)
	}
	if strings.Contains(body, record.PayerIdentityKey) || strings.Contains(body, f.channelID) {
		t.Fatalf("stats name a channel or payer: %s", body)
	}
	if code, stats, _ := channelAdminRequest(t, statsSrv, http.MethodGet, "/stats", ""); code != http.StatusOK || stats["channels"] != nil {
		t.Fatalf("public stats = %d %v", code, stats["channels"])
	}
}
