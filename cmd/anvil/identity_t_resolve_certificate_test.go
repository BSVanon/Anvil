package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/stretchr/testify/require"
)

func identityTAdmittedCertificate(t *testing.T, admitted *transaction.Transaction) *certificates.VerifiableCertificate {
	t.Helper()
	wire := pushdrop.Decode(admitted.Outputs[0].LockingScript)
	require.NotNil(t, wire)
	require.NotEmpty(t, wire.Fields)
	var cert certificates.VerifiableCertificate
	require.NoError(t, json.Unmarshal(wire.Fields[0], &cert))
	require.NotNil(t, cert.RevocationOutpoint)
	return &cert
}

func (f *identityTResolveFixture) wantFound(rule, label string, got identityTResolveResult, admitted *transaction.Transaction) error {
	if got.outcome != identityTFound {
		return identityTWant(rule, label, got, identityTFound)
	}
	key := faultCheckRule(rule, label+" returned a different identity key", got.key == hex.EncodeToString(f.subjectKey.Compressed()))
	return errors.Join(key, f.wantAdmittedCertificate(rule, label, got, admitted))
}

func (f *identityTResolveFixture) wantAdmittedCertificate(rule, label string, got identityTResolveResult, admitted *transaction.Transaction) error {
	want := identityTAdmittedCertificate(f.t, admitted)
	cert := got.certificate
	return errors.Join(
		faultCheckRule(rule, label+" returned a certificate different from admitted output 0", reflect.DeepEqual(cert, want)),
		faultCheckRule(rule, label+" returned a certificate with an invalid signature",
			cert != nil && cert.Verify(f.t.Context()) == nil))
}

func TestIdentityTHTTPAdmittedCertificate(t *testing.T) {
	f := newIdentityTResolveFixture(t, nil, 1)
	admitted := f.admit(1, identityTTarget, identityTDomain, false, false)
	want := identityTAdmittedCertificate(t, admitted)
	resigned := f.certificateAt(t, 1, true, identityTTarget, identityTDomain, *want.RevocationOutpoint)
	require.NoError(t, resigned.Verify(t.Context()))
	require.Equal(t, want.SerialNumber, resigned.SerialNumber)
	require.True(t, want.RevocationOutpoint.Equal(resigned.RevocationOutpoint))
	require.NotEqual(t, want.Fields, resigned.Fields)
	require.NotEqual(t, want.Signature, resigned.Signature)

	damaged := identityTAdmittedCertificate(t, admitted)
	damaged.Signature[len(damaged.Signature)-1] ^= 1
	require.Error(t, damaged.Verify(t.Context()))

	q := f.query(identityTTarget)
	result := func(cert *certificates.VerifiableCertificate) identityTResolveResult {
		return identityTHTTPOutcome(t.Context(), http.StatusOK, nil, identityTHTTPFoundBody(t, q, cert), q)
	}
	for _, control := range []struct{ label, rule string }{
		{"RT-HTTP-Control second live selector", "RR1"},
		{"RT-16 explicit-certifier binding", "RR12"},
		{"RT-17 first display request", "RR11"},
		{"RT-17 second display request", "RR11"},
	} {
		t.Run(control.label, func(t *testing.T) {
			require.NoError(t, f.wantFound(control.rule, control.label, result(want), admitted))
			for _, mutation := range []struct {
				name string
				cert *certificates.VerifiableCertificate
			}{{"resigned fields", resigned}, {"signature byte", damaged}} {
				t.Run(mutation.name, func(t *testing.T) {
					got := result(mutation.cert)
					require.Equal(t, identityTFound, got.outcome, "the response must reach the admitted-certificate check")
					violations, err := faultClassify(f.wantFound(control.rule, control.label, got, admitted), []string{control.rule})
					require.NoError(t, err)
					require.Contains(t, violations, control.rule)
				})
			}
		})
	}
}

func identityTHTTPFoundBody(t *testing.T, q identityTResolveRequest, cert *certificates.VerifiableCertificate) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"metanetHandles": "1.0", "handle": q.handle, "domain": q.domain,
		"identityKey": hex.EncodeToString(cert.Subject.Compressed()), "certificate": cert,
		"messagebox": identityTMessageBox, "ttl": 0, "revoked": false,
	})
	require.NoError(t, err)
	return body
}
