package main

import (
	"bytes"
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/stretchr/testify/require"
)

func TestIdentityTAdmittedCertificateControls(t *testing.T) {
	launch, route := identityTLaunchInProcessResolve, identityT3_1dRoute
	t.Cleanup(func() { identityTLaunchInProcessResolve, identityT3_1dRoute = launch, route })
	cases := make(map[string]identityTResolveCase)
	for _, tc := range identityTResolveCases {
		cases[tc.id] = tc
	}

	for _, control := range []struct {
		id, subject, handle, label string
		value                      bool
		rules                      []string
	}{
		{"RT-17", "in-process", identityTTarget, "display caller", false, []string{"RR11"}},
		{"RT-17", "in-process", identityTTarget, "value caller", true, []string{"RR11"}},
		{"RT-18", identityTLaunchProcess, identityTControl, "live control", false, []string{"RR9"}},
		{"RT-19", identityTLaunchProcess, identityTControl, "live control", false, []string{"RR9", "RR10"}},
		{"RT-22", identityTLaunchProcess, identityTControl, "live control", false, []string{"RR10"}},
		{"RT-24", identityTLaunchProcess, identityTControl, "live control", false, []string{"RR12"}},
		{"RT-25", identityTLaunchProcess, identityTControl, "live control", false, []string{"RR6", "RR9"}},
		{"RT-25", identityTLaunchProcess, identityTTarget, "candidate before read faults", false, []string{"RR6"}},
		{"RT-25", identityTLaunchHTTP, identityTTarget, "candidate before read faults", false, []string{"RR6"}},
	} {
		production := control.id == "RT-17" || control.id == "RT-19" || control.id == "RT-22" || control.id == "RT-24" ||
			control.id == "RT-25" && control.subject == identityTLaunchProcess
		fieldMutation := "resigned fields"
		if production {
			fieldMutation = "missing userName"
		}
		for _, mutation := range []string{fieldMutation, "signature byte"} {
			t.Run(control.id+"/"+control.subject+"/"+control.label+"/"+mutation, func(t *testing.T) {
				tc, ok := cases[control.id]
				require.True(t, ok)
				var firstCall, injected atomic.Bool
				registration := identityTRegistrationFactory()
				factory := func(f *identityTResolveFixture) identityTResolveSubject {
					matches := func(q identityTResolveRequest) bool {
						return q.handle == control.handle && q.value == control.value && firstCall.CompareAndSwap(false, true)
					}
					if production {
						build := identityTNodeResolver
						if control.id == "RT-19" {
							build = identityTDurableLaunchResolver
						}
						node := build(f).(identityTNodeSubject)
						return identityTHoldTestAdapter(func(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
							call := node
							if matches(q) {
								call.mutate = func(body []byte) []byte {
									injected.Store(true)
									return identityTMutateResolveBytes(t, body, mutation)
								}
							}
							return call.resolve(ctx, q)
						})
					}
					resolver := registration(f)
					return identityTHoldTestAdapter(func(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
						mutate := matches(q)
						got := resolver.resolve(ctx, q)
						if mutate && got.outcome == identityTFound {
							got.certificate = identityTMutateControlCertificate(t, f, q, got.certificate, mutation)
							injected.Store(true)
						}
						return got
					})
				}

				var result error
				if control.id == "RT-17" {
					result = tc.run(newIdentityTResolveFixture(t, factory, tc.slots))
				} else {
					identityTLaunchInProcessResolve = map[string]identityTResolveFactory{tc.id: factory}
					identityT3_1dRoute = func(f *identityTResolveFixture) {
						f.n.handler = identityTRegistrationHandler(f, factory(f))
					}
					result = identityTRunLaunchCase(t, tc, control.subject, identityTLaunchSlots[tc.id])
				}
				require.True(t, injected.Load(), "the first matching response must be Found and carry the mutation")
				if production {
					require.ErrorContains(t, result, control.label+" returned a certificate different from admitted output 0")
					invalid := control.label + " returned a certificate with an invalid signature"
					if mutation == "signature byte" {
						require.ErrorContains(t, result, invalid)
					} else {
						require.NotContains(t, result.Error(), invalid)
					}
				}
				observed, err := faultClassify(result, tc.rules)
				require.NoError(t, err)
				require.Len(t, observed, len(control.rules), "the first-call mutation was accepted or hit an unexpected control: %v", result)
				for _, rule := range control.rules {
					require.Contains(t, observed[rule].detail, control.label+" returned a certificate")
				}
			})
		}
	}
}

func identityTMutateControlCertificate(t *testing.T, f *identityTResolveFixture, q identityTResolveRequest, admitted *certificates.VerifiableCertificate, mutation string) *certificates.VerifiableCertificate {
	t.Helper()
	require.NotNil(t, admitted)
	if mutation == "signature byte" {
		damaged := *admitted
		damaged.Signature = bytes.Clone(admitted.Signature)
		damaged.Signature[len(damaged.Signature)-1] ^= 1
		require.Error(t, damaged.Verify(t.Context()))
		return &damaged
	}
	point := *admitted.RevocationOutpoint
	resigned := f.certificateAt(t, byte(point.Index/2), true, q.handle, q.domain, point)
	require.NoError(t, resigned.Verify(t.Context()))
	require.True(t, identityTHTTPCertificateMatches(t.Context(), resigned, q))
	require.True(t, admitted.Subject.IsEqual(&resigned.Subject))
	require.Equal(t, admitted.SerialNumber, resigned.SerialNumber)
	require.Equal(t, admitted.RevocationOutpoint, resigned.RevocationOutpoint)
	require.NotEqual(t, admitted.Fields, resigned.Fields)
	require.NotEqual(t, admitted.Signature, resigned.Signature)
	return resigned
}

func identityTMutateResolveBytes(t *testing.T, body []byte, mutation string) []byte {
	t.Helper()
	var cert certificates.VerifiableCertificate
	require.NoError(t, json.Unmarshal(body, &cert))
	require.NoError(t, cert.Verify(t.Context()))
	if mutation == "missing userName" {
		signature := bytes.Clone(cert.Signature)
		_, present := cert.Keyring["userName"]
		require.True(t, present)
		delete(cert.Keyring, "userName")
		require.NoError(t, cert.Verify(t.Context()))
		require.Equal(t, signature, []byte(cert.Signature))
	} else {
		cert.Signature[len(cert.Signature)-1] ^= 1
		require.Error(t, cert.Verify(t.Context()))
	}
	damaged, err := json.Marshal(&cert)
	require.NoError(t, err)
	return damaged
}
