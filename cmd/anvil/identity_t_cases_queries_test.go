package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func identityTTies(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	dir := t.TempDir()
	var rows []identityTLegacyRow
	var points []string
	var watches []faultWatch
	for _, seed := range []byte{13, 14, 15} {
		tx := f.tx(t, seed, true)
		rows = append(rows, identityTLegacyRow{tx: tx, at: 42})
		point := identityTPoint(tx, 0)
		points = append(points, point.String())
		watches = append(watches, faultWatch{identityTTopic, point})
	}
	slices.Sort(points)
	identityTLegacyDB(t, dir, f, rows...)
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	check := func() error {
		view := n.view([]faultQuery{f.bySubject(t),
			identityTQuery(t, map[string]any{"certifierKey": hex.EncodeToString(f.certifierKey.Compressed())})}, watches, identityTTopic)
		return errors.Join(identityTExpectLookup(t, view, 2, "RR7", points...), identityTExpectPage(view, "RR7", points...))
	}
	return errors.Join(check(), identityTAfterRestart(n, check))
}

func identityTPages(t *testing.T, _ string) error {
	var result error
	for _, mode := range []string{"offset", "cursor"} {
		t.Run(mode, func(t *testing.T) {
			if err := identityTPageMode(t, mode); err != nil {
				t.Log(err)
				result = errors.Join(result, err)
			}
		})
	}
	return result
}

func identityTPageMode(t *testing.T, mode string) error {
	t.Helper()
	f := newIdentityTFixture(t)
	incoming := f.tx(t, 18, true)
	var rows []identityTLegacyRow
	var prior []string
	for i := range 3 {
		tx := f.tx(t, byte(16+i*20), true)
		if mode == "cursor" {
			// The JSON BEEF budget admits two of these answers, then truncates.
			// Keep the padding in an unrelated output of the legacy transaction.
			padding := script.Script{script.OpFALSE, script.OpRETURN}
			require.NoError(t, padding.AppendPushData(make([]byte, 9<<18)))
			tx.AddOutput(&transaction.TransactionOutput{LockingScript: &padding})
		}
		rows = append(rows, identityTLegacyRow{tx: tx, at: int64(3 - i)})
		prior = append(prior, identityTPoint(tx, 0).String())
	}
	query := func(offset int) faultQuery {
		args := map[string]any{"identityKey": hex.EncodeToString(f.subjectKey.Compressed())}
		if mode == "offset" {
			args["limit"], args["offset"] = 2, offset
		}
		return identityTQuery(t, args)
	}
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f, rows...)
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	first := n.view([]faultQuery{query(0)}, nil)
	require.Len(t, first.Lookup, len(identityTLookups))
	identityTAdmit(t, n, incoming)

	result := identityTExpectLookup(t, first, 1, "RR7", prior[:2]...)
	for i, route := range identityTLookups {
		cursor := ""
		if mode == "cursor" {
			cursor = first.Lookup[i].Cursor
			result = errors.Join(result, faultCheckRule("RR7", route+" did not report a truncated page with a cursor",
				first.Lookup[i].Truncated == "true" && cursor != ""))
			if cursor == "" {
				continue
			}
		}
		second := n.lookupWithCursor(route, query(2), cursor)
		detail := fmt.Sprintf("%s %s continuation", route, mode)
		if second.Status != http.StatusOK {
			result = errors.Join(result, faultCheckRule("RR7", detail+" failed", false))
			continue
		}
		var answer struct{ Type string }
		require.NoError(t, json.Unmarshal(second.Body, &answer))
		result = errors.Join(result, faultCheckRule("RR7", detail+" did not return an output list", answer.Type == "output-list"))
		if first.Lookup[i].Status == http.StatusOK {
			secondPoints := identityTLookupPoints(t, route, second)
			if mode == "offset" {
				result = errors.Join(result, faultCheckRule("RR7", detail+" exceeded the page limit", len(secondPoints) <= 2))
			}
			combined := append(identityTLookupPoints(t, route, first.Lookup[i]), secondPoints...)
			result = errors.Join(result, identityTCheckContinuation(detail, combined, prior, identityTPoint(incoming, 0).String()))
		}
	}
	return result
}

func identityTCheckContinuation(detail string, combined, prior []string, incoming string) error {
	var original []string
	seen := make(map[string]bool)
	repeats := 0
	for _, point := range combined {
		if seen[point] {
			repeats++
			continue
		}
		seen[point] = true
		if point != incoming {
			original = append(original, point)
		}
	}
	return errors.Join(
		faultCheckRule("RR7", detail+" lost, added or reordered an outpoint in the pre-insert view", slices.Equal(original, prior)),
		faultCheckRule("RR7", detail+" repeated more than one outpoint", repeats <= 1))
}

func identityTFiltered(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	dir := t.TempDir()
	const limit = 1
	match := f.tx(t, 19, true)
	rows := []identityTLegacyRow{{tx: match, at: 1}}
	wantCandidates := []string{identityTPoint(match, 0).String()}
	// The newer candidates share the exact userName index key and miss
	// the additional handle filter. They survive conformance checks.
	for i := range limit + 1 {
		cert := f.certificateForHandle(t, byte(20+i), true, "other")
		body, err := json.Marshal(cert)
		require.NoError(t, err)
		tx := overlaytest.SpendingTx(t, f.output(t, body))
		rows = append(rows, identityTLegacyRow{tx: tx, at: int64(2 + i)})
		wantCandidates = append(wantCandidates, identityTPoint(tx, 0).String())
	}
	identityTLegacyDB(t, dir, f, rows...)
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	// 3.0c adds candidates carrying the actual serving-withhold mark.
	query := identityTQuery(t, map[string]any{
		"attributes": map[string]string{"userName": identityTName, "handle": "sample"}, "limit": limit,
	})
	slices.Reverse(wantCandidates)
	return errors.Join(
		identityTExpectLookup(t, n.view([]faultQuery{f.bySubject(t)}, nil), 1, "RR1", wantCandidates...),
		identityTExpectLookup(t, n.view([]faultQuery{query}, nil), 1, "RR1", identityTPoint(match, 0).String()))
}

// Admit the candidate to the engine regardless of the manager verdict so the
// live index event independently has to make the right decision.
type identityTEventManager struct{ engine.TopicManager }

func (identityTEventManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
}

func identityTDuplicates(t *testing.T, subject string) error {
	f := newIdentityTFixture(t)
	cert := f.certificate(t, 22, true)
	body, err := json.Marshal(cert)
	require.NoError(t, err)
	validKey, err := json.Marshal(cert.Keyring["handle"])
	require.NoError(t, err)
	oldKey := append([]byte(`"handle":`), validKey...)
	require.Contains(t, string(body), string(oldKey))
	invalidLast := bytes.Replace(body, oldKey, append(bytes.Clone(oldKey), []byte(`,"handle":"invalid"`)...), 1)
	var result error
	for _, variant := range []struct {
		name string
		body []byte
		want bool
	}{
		{"top-level", identityTConnective(t, body, "", "serialNumber", "alternate"), true},
		{"fields", identityTConnective(t, body, "fields", "handle", "alternate"), true},
		{"keyring", identityTConnective(t, body, "keyring", "handle", "alternate"), true},
		{"keyring-last-invalid", invalidLast, false},
	} {
		t.Run(variant.name, func(t *testing.T) {
			tx := overlaytest.SpendingTx(t, f.output(t, variant.body))
			if subject == "standalone" {
				checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
				expected := topics.Verdict{Kind: topics.Admit}
				if !variant.want {
					expected = topics.Verdict{Kind: topics.Refused, Code: "keyring_decrypt"}
				}
				result = faultKeepViolation(result, faultCheckRule("RR8", variant.name+" standalone verdict differs",
					verdict == expected && (checked != nil) == variant.want))
				return
			}
			point := identityTPoint(tx, 0)
			var want []string
			if variant.want {
				want = []string{point.String()}
			}
			dir := t.TempDir()
			if subject == "conversion" || (subject == "index" && !variant.want) {
				// Seed a pre-upgrade primary for the invalid index event.
				// The live storage hook requires parseable revelation evidence.
				identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx, noItem: subject == "index"})
			}
			n := newFaultNode(t, dir, nil, true)
			identityTAwaitPass(n)
			switch subject {
			case "index":
				if variant.want {
					manager, ok := n.rt.v3Eng.GetTopicManager(identityTTopic)
					require.True(t, ok)
					n.rt.v3Eng.RegisterTopicManager(identityTTopic, identityTEventManager{manager})
					identityTAdmit(t, n, tx)
				} else {
					service, ok := n.rt.v3Eng.GetLookupService(identityTService)
					require.True(t, ok)
					body, err := tx.AtomicBEEF(false)
					require.NoError(t, err)
					require.NoError(t, service.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{
						Topic: identityTTopic, AtomicBEEF: body, OutputIndex: point.Index,
					}))
				}
				stored := n.stored(identityTTopic, point)
				require.True(t, stored.Found && !stored.Spent, "index event requires a live engine record")
			case "admission":
				manager := topics.NewIdentityTopicManager()
				got, err := manager.AdmitContext(t.Context(), tx.Bytes(), nil)
				require.NoError(t, err)
				result = faultKeepViolation(result, faultCheckRule("RR8", variant.name+" manager verdict differs",
					(got != nil && slices.Contains(got.OutputsToAdmit, 0)) == variant.want))
				steak, err := n.submit(t.Context(), tx, []string{identityTTopic}, engine.SubmitModeHistorical, false, nil)
				require.NoError(t, err)
				result = faultKeepViolation(result, faultCheckRule("RR8", variant.name+" daemon admission verdict differs",
					faultAdmitted(steak, identityTTopic, 0) == variant.want))
			}
			view := n.view([]faultQuery{identityTByPoint(t, point)}, nil, identityTTopic)
			if subject == "conversion" && variant.want {
				bootIdentityRecord(t, n.rt.overlayDir.DB(), point)
			}
			result = errors.Join(result, identityTExpectLookup(t, view, 1, "RR8", want...))
			if subject != "index" {
				result = errors.Join(result, identityTExpectPage(view, "RR8", want...))
			}
		})
	}
	return result
}

func identityTThreeSurfaces(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	live, refused := f.tx(t, 23, true), f.tx(t, 24, false)
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: live, noItem: true}, identityTLegacyRow{tx: refused})
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	good, bad := identityTPoint(live, 0), identityTPoint(refused, 0)
	check := func() error {
		view := n.view([]faultQuery{identityTByPoint(t, good), identityTByPoint(t, bad)},
			[]faultWatch{{identityTTopic, good}, {identityTTopic, bad}}, identityTTopic)
		require.Len(t, view.Lookup, 2*len(identityTLookups))
		return errors.Join(identityTExpectLookup(t, faultView{Lookup: view.Lookup[:2]}, 1, "RR3", good.String()),
			identityTExpectLookup(t, faultView{Lookup: view.Lookup[2:]}, 1, "RR1"),
			identityTExpectPage(view, "RR1", good.String()))
	}
	ready := check()
	require.NoError(t, n.rt.identityLookup.MarkDirty())
	return errors.Join(ready, check())
}
