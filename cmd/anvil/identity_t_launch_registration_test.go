package main

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/stretchr/testify/require"
)

func TestIdentityTLaunchRegistration(t *testing.T) {
	launch, route := identityTLaunchInProcessResolve, identityT3_1dRoute
	process, anchor := identityTInProcessResolve, identityT3_1aAnchor
	codec, request := identityTWriteExactPeer, identityTBuildExactPeerRequest
	t.Cleanup(func() {
		identityTLaunchInProcessResolve, identityT3_1dRoute = launch, route
		identityTInProcessResolve, identityT3_1aAnchor = process, anchor
		identityTWriteExactPeer, identityTBuildExactPeerRequest = codec, request
	})
	identityTInProcessResolve, identityT3_1aAnchor = nil, nil
	identityTWriteExactPeer, identityTBuildExactPeerRequest = nil, nil

	factory := identityTRegistrationFactory()
	identityTLaunchInProcessResolve = make(map[string]identityTResolveFactory)
	for id := range identityTLaunchSlots {
		identityTLaunchInProcessResolve[id] = factory
	}
	identityT3_1dRoute = func(f *identityTResolveFixture) {
		f.n.handler = identityTRegistrationHandler(f, factory(f))
	}
	// Direct adapters for RT-16 and RT-17 are absent. The shared route
	// satisfies their HTTP arms and the launch arms. Every future pair is
	// still registered with its original expectation.
	pending := make(map[faultPair]faultExpectation)
	for _, tc := range identityTResolveCases {
		for pair, owner := range identityTPendingBaseline {
			if pair.caseID == tc.id && (owner == identityTFutureRelease || pair.subject == "in-process" && (tc.id == "RT-16" || tc.id == "RT-17")) {
				pending[pair] = identityTFaultExpectation(pair, identityTPendingPair{owner, tc.rules})
			}
		}
	}
	require.Len(t, pending, 29)
	identityTRunResolveCases(newFaultSuite(t, pending))
}

func identityTRegistrationFactory() identityTResolveFactory {
	fixtureSpends := make(map[*identityTResolveFixture]map[string]string)
	return func(f *identityTResolveFixture) identityTResolveSubject {
		f.rotateAnchor = func() {}
		spends := fixtureSpends[f]
		if spends == nil {
			spends = make(map[string]string)
			fixtureSpends[f] = spends
			f.t.Cleanup(func() { delete(fixtureSpends, f) })
		}
		return identityTHoldTestAdapter(func(ctx context.Context, q identityTResolveRequest) identityTResolveResult {
			got := identityTRegistrationRead(ctx, f, q, spends)
			if f.beforeReturn != nil && f.beforeReturn(ctx) == nil {
				return identityTRegistrationRead(ctx, f, q, spends)
			}
			return got
		})
	}
}

// The test adapter reads the fixture's stored records and uses its scripted
// providers and branch evidence.
func identityTRegistrationRead(ctx context.Context, f *identityTResolveFixture, q identityTResolveRequest, spends map[string]string) identityTResolveResult {
	unavailable := identityTResolveResult{outcome: identityTUnavailable}
	storeError := identityTResolveResult{outcome: identityTUnavailable, reason: "store_error"}
	if f.candidateReadFault != nil && f.candidateReadFault(q) != nil {
		return storeError
	}
	ctx = provenance.WithRequester(ctx, provenance.RequesterPublic)
	rows, _, _, err := f.n.rt.anvilStore.FindTopicOutputsPage(ctx, identityTTopic, nil, 128)
	if err != nil {
		return storeError
	}
	topic := identityTTopic
	for _, row := range rows {
		visible, err := f.n.rt.anvilStore.FindOutput(ctx, &row.Outpoint, &topic, nil, false)
		if err != nil || visible == nil || visible.Spent {
			continue
		}
		cert := identityTAdmittedCertificate(f.t, row.Beef.FindTransactionByHash(&row.Outpoint.Txid))
		if !identityTHTTPCertificateMatches(ctx, cert, q) {
			continue
		}
		_, err = f.n.rt.v3Eng.Storage.FindOutput(ctx, &row.Outpoint, &topic, nil, false)
		if err != nil {
			return storeError
		}
		point := cert.RevocationOutpoint.String()
		hash, err := f.n.rt.headerStore.HashAtHeight(identityTSpendHeight)
		if err == nil && spends[point] == hash.String() {
			if f.spendDecisionBranch != nil {
				f.spendDecisionBranch(spends[point])
			}
			continue
		}
		checked, err := spendwatch.New(f.spendCfg).CheckDetailedFresh(ctx, point)
		if err != nil {
			return unavailable
		}
		switch checked.Status {
		case spendwatch.StatusSpent:
			if hash != nil && checked.SpentBy.Confirmed {
				spends[point] = hash.String()
				if f.spendDecisionBranch != nil {
					f.spendDecisionBranch(spends[point])
				}
			}
		case spendwatch.StatusUnspent:
			return identityTResolveResult{outcome: identityTFound, key: hex.EncodeToString(cert.Subject.Compressed()), certificate: cert}
		}
	}
	return unavailable
}

func identityTRegistrationHandler(f *identityTResolveFixture, resolve identityTResolveSubject) http.Handler {
	fallback := f.n.handler
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/metanet-handles/") {
			fallback.ServeHTTP(w, r)
			return
		}
		parts := strings.Split(r.URL.Path, "/")
		q := identityTResolveRequest{handle: r.URL.Query().Get("handle"), domain: parts[3], certifier: parts[2]}
		got := resolve.resolve(r.Context(), q)
		w.Header().Set("Content-Type", "application/json")
		if got.outcome == identityTFound {
			_, _ = w.Write(identityTHTTPFoundBody(f.t, q, got.certificate))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"metanetHandles":"1.0","error":{"code":"unavailable","message":"retry"}}`)
	})
}
