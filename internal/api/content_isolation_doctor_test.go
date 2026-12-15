package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestContentIsolationDoctorUsesUngatedIdentityRoute(t *testing.T) {
	const identity = "02abcdef"
	for _, tc := range []struct {
		name string
		wire func(*Server)
	}{
		{"free node", func(*Server) {}},
		{"priced node", func(s *Server) { s.paymentGate = testGate(t, 100) }},
		{"token-gated node", func(s *Server) {
			s.tokenGate = NewTokenGate(NewTopicMonetizationResolver(s.envelopeStore), true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServerWithConfig(t, func(cfg *ServerConfig) {
				cfg.IdentityPub = identity
				cfg.IsolatedHost = isolatedTestParent
			})
			tc.wire(srv)
			rebuildRoutes(srv)
			result := doctor.ContentIsolationResult(context.Background(), doctor.Inputs{
				ContentIsolatedHost: isolatedTestParent,
				NodeIdentity:        identity,
				IsolationProbe:      apiIdentityProbe(srv),
			})
			if result.Status != doctor.StatusOK {
				t.Fatalf("doctor result = %#v", result)
			}
		})
	}

	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.IdentityPub = "02other"
		cfg.IsolatedHost = isolatedTestParent
	})
	result := doctor.ContentIsolationResult(context.Background(), doctor.Inputs{
		ContentIsolatedHost: isolatedTestParent,
		NodeIdentity:        identity,
		IsolationProbe:      apiIdentityProbe(srv),
	})
	if result.Status != doctor.StatusWarn {
		t.Fatalf("wrong-identity result = %#v", result)
	}
}

func apiIdentityProbe(srv *Server) func(context.Context, string) (string, error) {
	return func(ctx context.Context, endpoint string) (string, error) {
		target, err := url.Parse(endpoint)
		if err != nil {
			return "", err
		}
		req := httptest.NewRequest(http.MethodGet, target.RequestURI(), nil).WithContext(ctx)
		req.Host = target.Host
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return "", &apiProbeStatusError{status: rec.Code}
		}
		var body struct {
			Identity string `json:"identity_key"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			return "", err
		}
		return body.Identity, nil
	}
}

type apiProbeStatusError struct{ status int }

func (e *apiProbeStatusError) Error() string { return http.StatusText(e.status) }
