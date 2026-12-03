package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestAdminUpgradeGetPatchRoundTrip(t *testing.T) {
	desired := map[string]any{"enabled": false, "delay_seconds": float64(86400), "generation": float64(1), "updated_at": float64(100)}
	status := func() map[string]any {
		return map[string]any{
			"desired": desired, "observed": nil, "observed_reason": "observed_missing",
			"effective_from_this_node": false, "timer_installed": true,
		}
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		UpgradeStatus: func() (any, error) { return status(), nil },
		UpgradePatch: func(enabled *bool, delay *int64) (any, error) {
			if enabled != nil {
				desired["enabled"] = *enabled
			}
			if delay != nil {
				desired["delay_seconds"] = float64(*delay)
			}
			desired["generation"] = desired["generation"].(float64) + 1
			return status(), nil
		},
	}})
	patched := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":true,"delay_seconds":172800}`)
	if patched.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", patched.Code, patched.Body.String())
	}
	if got := patched.Header().Get("Automatic-Update-Effect"); got != upgradePatchAcceptedEffect {
		t.Fatalf("PATCH effect header=%q", got)
	}
	got := tokenAdminRequest(srv, http.MethodGet, "/admin/upgrade", "token", "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", got.Code, got.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	gotDesired := body["desired"].(map[string]any)
	if gotDesired["enabled"] != true || gotDesired["delay_seconds"] != float64(172800) || gotDesired["generation"] != float64(2) {
		t.Fatalf("desired=%v", gotDesired)
	}
}

func TestAdminUpgradePatchValidationAndAuthorization(t *testing.T) {
	calls := 0
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		UpgradePatch: func(*bool, *int64) (any, error) { calls++; return map[string]any{}, nil },
	}})
	for _, body := range []string{`{}`, `{"delay_seconds":-1}`, `{"delay_seconds":2592001}`, `{"unknown":true}`, `{"enabled":true,"enabled":false}`, `{"enabled":null}`} {
		response := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", body)
		if response.Code != http.StatusBadRequest {
			t.Errorf("body=%s status=%d response=%s", body, response.Code, response.Body.String())
		}
	}
	unauthorized := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "wrong", `{"enabled":true}`)
	if unauthorized.Code != http.StatusUnauthorized || calls != 0 {
		t.Fatalf("unauthorized status=%d calls=%d", unauthorized.Code, calls)
	}
	oversized := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":"`+strings.Repeat("x", maxAdminJSONBody)+`"}`)
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status=%d body=%s", oversized.Code, oversized.Body.String())
	}
}

func TestAdminUpgradePatchCORSPreflight(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	request := httptest.NewRequest(http.MethodOptions, "/admin/upgrade", nil)
	request.Header.Set("Origin", "https://client.invalid")
	request.Header.Set("Access-Control-Request-Method", http.MethodPatch)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent || !headerHasToken(recorder.Header().Get("Access-Control-Allow-Methods"), http.MethodPatch) {
		t.Fatalf("status=%d methods=%q", recorder.Code, recorder.Header().Get("Access-Control-Allow-Methods"))
	}
}

func TestAdminUpgradePatchReportsUnrecognizedUnitWithoutWriting(t *testing.T) {
	calls := 0
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		UpgradePatch: func(*bool, *int64) (any, error) {
			calls++
			return nil, ErrUpgradeUnitUnrecognized
		},
	}})
	response := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":true}`)
	if response.Code != http.StatusConflict || calls != 1 || !strings.Contains(response.Body.String(), `"error":"unit_unrecognized"`) {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
	}
}

func TestAdminUpgradePatchNamesEachUnitRefusalCause(t *testing.T) {
	tests := []struct {
		err                   error
		code, message, reason string
	}{
		{&UpgradeUnitError{Cause: ErrUpgradeUnitUnrecognized, Reason: updatepolicy.UnitReasonUser}, "unit_unrecognized", "root did not recognize this node's unit; run 'sudo anvil doctor' to see why", updatepolicy.UnitReasonUser},
		{ErrUpgradeUnitChanged, "unit_changed", "this node's unit changed since root last checked it; run 'sudo anvil doctor'", ""},
		{ErrUpgradeUnitUnchecked, "unit_unchecked", "root has not checked this node's unit; run 'sudo anvil doctor'", ""},
	}
	for _, test := range tests {
		srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
			UpgradePatch: func(*bool, *int64) (any, error) { return nil, test.err },
		}})
		response := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":true}`)
		var body map[string]string
		if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: status=%d body=%s", test.code, response.Code, response.Body.String())
		}
		if body["error"] != test.code || body["message"] != test.message || body["reason"] != test.reason {
			t.Fatalf("%s: body=%v", test.code, body)
		}
		if _, ok := body["reason"]; ok != (test.reason != "") {
			t.Fatalf("%s: reason present=%v", test.code, ok)
		}
	}
}

func TestAdminUpgradePatchEchoesOnlyFixedUnitReasons(t *testing.T) {
	for reason := range updatepolicy.UnitRecognitionReasons {
		t.Run(reason, func(t *testing.T) {
			srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
				UpgradePatch: func(*bool, *int64) (any, error) {
					return nil, &UpgradeUnitError{Cause: ErrUpgradeUnitUnrecognized, Reason: reason}
				},
			}})
			response := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":true}`)
			var body map[string]string
			if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &body) != nil || body["reason"] != reason {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestAdminUpgradePatchNormalizesUntrustedUnitReasons(t *testing.T) {
	for _, reason := range []string{"<script>", strings.Repeat("x", 4096)} {
		srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
			UpgradePatch: func(*bool, *int64) (any, error) {
				return nil, &UpgradeUnitError{Cause: ErrUpgradeUnitUnrecognized, Reason: reason}
			},
		}})
		response := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":true}`)
		var body map[string]string
		if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &body) != nil ||
			body["reason"] != updatepolicy.UnitReasonUnrecognized || strings.Contains(response.Body.String(), reason) {
			t.Fatalf("reason=%q status=%d body=%s", reason, response.Code, response.Body.String())
		}
	}
}
