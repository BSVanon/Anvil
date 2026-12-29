package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type identityTOutcome string

const (
	identityTUnrecognized identityTOutcome = "Unrecognized"
	identityTFound        identityTOutcome = "Found"
	identityTRevoked      identityTOutcome = "Revoked"
	identityTNotFound     identityTOutcome = "NotFound"
	identityTUnavailable  identityTOutcome = "Unavailable"
)

type identityTResolveRequest struct {
	handle, domain, certifier string
	discover, value           bool
	maxRevocationAge          time.Duration
	header                    http.Header
	remoteAddr                string
}

type identityTResolveResult struct {
	outcome     identityTOutcome
	reason      string
	key         string
	checkedAt   time.Time
	status      int
	header      http.Header
	certificate *certificates.VerifiableCertificate

	errorCode, errorMessage string
}

type identityTResolveSubject interface {
	resolve(context.Context, identityTResolveRequest) identityTResolveResult
}

type identityTResolveFactory func(*identityTResolveFixture) identityTResolveSubject

// 3.1b and 3.1c register each resolver case as its seams become available.
// The same adapter can serve several cases. Each factory gets a fresh
// scenario and runs again after the node reopens.
var identityTInProcessResolve = map[string]identityTResolveFactory{}

type identityTHTTPResolve struct{ node *faultNode }

func (s identityTHTTPResolve) resolve(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
	path := fmt.Sprintf("/metanet-handles/%s/%s/resolve?%s",
		url.PathEscape(q.certifier), url.PathEscape(q.domain), url.Values{"handle": {q.handle}}.Encode())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if q.header != nil {
		req.Header = q.header.Clone()
	}
	if q.remoteAddr != "" {
		req.RemoteAddr = q.remoteAddr
	}
	w := httptest.NewRecorder()
	s.node.handler.ServeHTTP(w, req)
	resp := w.Result()
	defer resp.Body.Close()
	return identityTHTTPOutcome(ctx, resp.StatusCode, resp.Header, w.Body.Bytes(), q)
}

func identityTHTTPOutcome(ctx context.Context, status int, header http.Header, body []byte, q identityTResolveRequest) identityTResolveResult {
	result := identityTResolveResult{outcome: identityTUnrecognized, status: status, header: header.Clone()}
	// BRC-169 §§5.2–5.3 (brc100-mcp, brcs c2cfa5d78d4588fa4c794025eb9de0185af3fee9,
	// peer-to-peer/0169.md) and §3.1d's HTTP response contract.
	var envelope struct {
		Version     string                              `json:"metanetHandles"`
		Handle      string                              `json:"handle"`
		Domain      string                              `json:"domain"`
		Key         string                              `json:"identityKey"`
		Certificate *certificates.VerifiableCertificate `json:"certificate"`
		MessageBox  string                              `json:"messagebox"`
		TTL         *int                                `json:"ttl"`
		Revoked     *bool                               `json:"revoked"`
		Error       *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Version != "1.0" {
		return result
	}
	if status == http.StatusOK {
		cert := envelope.Certificate
		key, keyErr := ec.PublicKeyFromString(envelope.Key)
		box, boxErr := url.Parse(envelope.MessageBox)
		if envelope.Error == nil && envelope.Handle != "" && envelope.Handle == strings.ToLower(q.handle) &&
			envelope.Domain != "" && envelope.Domain == strings.ToLower(q.domain) && len(envelope.Key) == 66 &&
			keyErr == nil && cert != nil && cert.Subject.X != nil && cert.Subject.IsEqual(key) &&
			cert.SerialNumber != "" && cert.Certifier.X != nil &&
			cert.RevocationOutpoint != nil && len(cert.Signature) > 0 &&
			cert.Fields["handle"] != "" && cert.Fields["domain"] != "" &&
			boxErr == nil && box.Scheme == "https" && box.Hostname() != "" &&
			envelope.TTL != nil && *envelope.TTL >= 0 && envelope.Revoked != nil && !*envelope.Revoked &&
			identityTHTTPCertificateMatches(ctx, cert, q) {
			result.outcome, result.key = identityTFound, envelope.Key
			result.certificate = cert
		}
	} else if envelope.Error != nil && envelope.Error.Message != "" {
		result.errorCode, result.errorMessage = envelope.Error.Code, envelope.Error.Message
		switch {
		case status == http.StatusGone && envelope.Error.Code == "handle-revoked":
			result.outcome = identityTRevoked
		case status == http.StatusNotFound && envelope.Error.Code == "handle-not-found":
			result.outcome = identityTNotFound
		case status == http.StatusServiceUnavailable && envelope.Error.Code == "unavailable":
			result.outcome = identityTUnavailable
		}
	}
	return result
}

func identityTHTTPCertificateMatches(ctx context.Context, cert *certificates.VerifiableCertificate, q identityTResolveRequest) bool {
	if cert.Type != identityTHandleType || !strings.EqualFold(hex.EncodeToString(cert.Certifier.Compressed()), q.certifier) ||
		len(cert.Keyring) == 0 {
		return false
	}
	anyone, err := wallet.NewCompletedProtoWallet(nil)
	if err != nil {
		return false
	}
	copy := *cert
	fields, err := copy.DecryptFields(ctx, anyone, false, "")
	return err == nil && strings.ToLower(fields["handle"]) == strings.ToLower(q.handle) &&
		strings.ToLower(fields["domain"]) == strings.ToLower(q.domain)
}

func identityTWant(rule, detail string, result identityTResolveResult, want identityTOutcome) error {
	return faultCheckRule(rule, fmt.Sprintf("%s: got %s (HTTP %d), want %s", detail, result.outcome, result.status, want),
		result.outcome == want)
}

func identityTHTTPPositiveControl(t *testing.T, _ string) error {
	if identityT3_1dRoute == nil {
		return identityTMissingSeam("3.1d route adapter", []string{"RR1"})
	}
	f := newIdentityTResolveFixture(t, nil, 1)
	f.routeSeams, f.subjectAPI = identityT3_1dRoute, nil
	// Two live selectors share a subject. A route copying the live-control
	// certificate into the other 200 must fail even if its envelope is correct.
	admitted := f.admit(1, identityTTarget, identityTDomain, false, false)
	got := f.resolve(identityTTarget)
	return errors.Join(f.control("RR1"), f.wantFound("RR1", "second live selector", got, admitted))
}

func TestIdentityTHTTPResolveMapping(t *testing.T) {
	f := newIdentityTFixture(t)
	q := identityTResolveRequest{handle: "Candidate", domain: "Example.TEST", certifier: hex.EncodeToString(f.certifierKey.Compressed())}
	cert := f.certificateAt(t, 1, true, strings.ToLower(q.handle), strings.ToLower(q.domain),
		identityTPoint(f.resolveFunding(t, 1), 0))
	key := hex.EncodeToString(f.subjectKey.Compressed())
	success := map[string]any{
		"metanetHandles": "1.0", "handle": "candidate", "domain": "example.test",
		"identityKey": key, "certificate": cert, "messagebox": identityTMessageBox, "ttl": 0, "revoked": false,
	}
	check := func(t *testing.T, want identityTOutcome) {
		body, err := json.Marshal(success)
		require.NoError(t, err)
		got := identityTHTTPOutcome(t.Context(), http.StatusOK, nil, body, q)
		require.Equal(t, want, got.outcome)
		if want == identityTFound {
			require.Equal(t, key, got.key)
		}
	}
	t.Run("complete", func(t *testing.T) { check(t, identityTFound) })
	withoutKeyring := *cert
	withoutKeyring.Keyring = nil
	wrongType := *cert
	wrongType.Type = "unrelated"
	wrongCertifier := *cert
	wrongCertifier.Certifier = *f.subjectKey
	for _, tc := range []struct {
		name string
		cert *certificates.VerifiableCertificate
	}{
		{"missing keyring", &withoutKeyring},
		{"unrelated certificate type", &wrongType},
		{"wrong certifier", &wrongCertifier},
		{"live control certificate", f.certificateAt(t, 2, true, identityTControl, strings.ToLower(q.domain), *cert.RevocationOutpoint)},
		{"different certificate domain", f.certificateAt(t, 3, true, strings.ToLower(q.handle), "other.test", *cert.RevocationOutpoint)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			success["certificate"] = tc.cert
			defer func() { success["certificate"] = cert }()
			check(t, identityTUnrecognized)
		})
	}
	for _, field := range []string{"metanetHandles", "handle", "domain", "identityKey", "certificate", "messagebox", "ttl", "revoked"} {
		t.Run("missing "+field, func(t *testing.T) {
			value := success[field]
			delete(success, field)
			check(t, identityTUnrecognized)
			success[field] = value
		})
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"handle", "Candidate"}, {"domain", "Example.TEST"}, {"domain", "other.test"},
		{"identityKey", hex.EncodeToString(f.certifierKey.Compressed())}, {"certificate", map[string]any{"subject": key}},
		{"messagebox", "http://example.test"}, {"ttl", -1}, {"revoked", true},
	} {
		t.Run("invalid "+tc.field, func(t *testing.T) {
			value := success[tc.field]
			success[tc.field] = tc.value
			check(t, identityTUnrecognized)
			success[tc.field] = value
		})
	}
	for _, tc := range []struct {
		label  string
		status int
		body   string
		want   identityTOutcome
	}{
		{"partial binding", 200, `{"metanetHandles":"1.0","identityKey":"key","ttl":60}`, identityTUnrecognized},
		{"revoked", 410, `{"metanetHandles":"1.0","error":{"code":"handle-revoked","message":"revoked"}}`, identityTRevoked},
		{"missing", 404, `{"metanetHandles":"1.0","error":{"code":"handle-not-found","message":"missing"}}`, identityTNotFound},
		{"unavailable", 503, `{"metanetHandles":"1.0","error":{"code":"unavailable","message":"retry"}}`, identityTUnavailable},
		{"missing route", 404, "404 page not found\n", identityTUnrecognized},
		{"wrong envelope", 404, `{"error":{"code":"handle-not-found","message":"missing"}}`, identityTUnrecognized},
		{"wrong status", 503, `{"metanetHandles":"1.0","error":{"code":"handle-not-found","message":"missing"}}`, identityTUnrecognized},
		{"non-success body", 200, `{"metanetHandles":"1.0","error":{"code":"unavailable","message":"retry"}}`, identityTUnrecognized},
		{"wrong code", 429, `{"metanetHandles":"1.0","error":{"code":"rate-limited","message":"retry"}}`, identityTUnrecognized},
		{"missing message", 404, `{"metanetHandles":"1.0","error":{"code":"handle-not-found"}}`, identityTUnrecognized},
	} {
		t.Run(tc.label, func(t *testing.T) {
			require.Equal(t, tc.want, identityTHTTPOutcome(t.Context(), tc.status, nil, []byte(tc.body), q).outcome)
		})
	}
}
