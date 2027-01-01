package lookups

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestIdentityConversionRulesAndExactKeys(t *testing.T) {
	f := NewIdentityServeFixture(t)
	s := f.Service
	bootIdentityLookup(t, s)
	tx, subject, certifier := IdentityServeCertificate(t, 119)
	future := f.Admit(t, tx, false)
	tx, _, _ = IdentityServeCertificate(t, 120)
	legacy := f.Admit(t, tx, false)
	tx, _, _ = IdentityServeCertificate(t, 121)
	broken := f.Admit(t, tx, false)

	rec := writerRecord(t, s.writer, future)
	rec.Rules = identityRecordRules + 1
	body, err := json.Marshal(rec)
	require.NoError(t, err)
	putIdentityEventRow(t, s.db, identityItemPrefix+keySuffix(future), body)
	f.LegacyRows(t, legacy, subject, certifier, true)
	require.NoError(t, s.db.Delete(identityHashKey(identityKeyIndexPrefix, subject, &broken.Txid, broken.Index), nil))
	for _, query := range []string{
		`{"identityKey":"` + subject + `"}`, `{"certifierKey":"` + certifier + `"}`, `{"outpoint":"` + future.String() + `"}`,
	} {
		before := identityNonCurrentSkipped.Load()
		answer, err := s.selectIdentity(t.Context(), &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: []byte(query)})
		require.NoError(t, err)
		for _, row := range answer.Formulas {
			require.Equal(t, broken, row.Outpoint)
		}
		require.Greater(t, identityNonCurrentSkipped.Load(), before)
	}
	require.NoError(t, s.RunIdentityConversion(t.Context()))
	require.Equal(t, 2, s.IdentityIndexStatus().Rewritten)
	require.Equal(t, 1, s.IdentityIndexStatus().Converted)
	got := writerRecord(t, s.writer, future)
	require.Equal(t, identityRecordRules, got.Rules)
	require.Equal(t, rec.AdmittedAt, got.AdmittedAt)
	require.Greater(t, writerRecord(t, s.writer, legacy).AdmittedAt, rec.AdmittedAt)

	fault := writerFaultDB(s.writer)
	noCheck := func(_ context.Context, _ *transaction.Transaction, _ uint32) (*topics.CheckedIdentity, topics.Verdict) {
		t.Fatal("an exact record reached the full check")
		return nil, topics.Verdict{}
	}
	require.NoError(t, s.runIdentityConversion(t.Context(), noCheck))
	require.Zero(t, fault.writes)
}

func TestIdentityConversionClearance(t *testing.T) {
	released := earlierReleasedIdentityRules
	t.Cleanup(func() { earlierReleasedIdentityRules = released })
	// Supply a synthetic released predecessor. The compiled-in list is empty.
	const testReleasedRules = 2
	earlierReleasedIdentityRules = []int{testReleasedRules}
	for _, fence := range []string{"none", "outpoint", "revelation", string(identityReplayedAfterSpend), string(identityRevelationRevoked)} {
		t.Run(fence, func(t *testing.T) {
			s := newIdentityLookup(t)
			require.Equal(t, health.IdentityIndexClosed, s.IdentityIndexStatus().State)
			require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
			require.Equal(t, health.IdentityIndexUnconverted, s.IdentityIndexStatus().State)
			op, rec := publicWriterRecord(t, s.writer, 122)
			rev := writerRevision(t, s.writer)
			require.NoError(t, s.writer.write(op, rec, rev, false))
			require.NoError(t, s.writer.store.SettleOwed(t.Context(), &overlay.AppliedTransaction{
				Topic: topics.IdentityTopicName, Txid: &op.Txid,
			}, false))
			at := writerRecord(t, s.writer, op).AdmittedAt
			code := identityRefused
			if fence == string(identityReplayedAfterSpend) || fence == string(identityRevelationRevoked) {
				code = identityWithholdCode(fence)
			}
			require.NoError(t, s.writer.withhold(op, code, true, rev))
			marker, err := json.Marshal(identityConversionMarker{Rules: testReleasedRules, At: 1})
			require.NoError(t, err)
			putIdentityEventRow(t, s.db, identityConvertedKey, marker)
			_, _, rgone := writerEvidenceKeys(t, s.writer, op)
			switch fence {
			case "outpoint":
				putIdentityEventRow(t, s.db, identityTombstonePrefix+keySuffix(op), []byte(`{"at":1}`))
			case "revelation":
				body, err := identityRevelationTombstone(op, 1)
				require.NoError(t, err)
				putIdentityEventRow(t, s.db, rgone, body)
			}
			fault := writerFaultDB(s.writer)
			s.writer.store.LoadCompletionCounts(true, nil)
			check := func(ctx context.Context, tx *transaction.Transaction, vout uint32) (*topics.CheckedIdentity, topics.Verdict) {
				require.Equal(t, health.IdentityIndexConverting, s.IdentityIndexStatus().State)
				return topics.CheckIdentityOutput(ctx, tx, vout)
			}
			before := identityWriterRows(t, s.db)
			if fence == "none" {
				fault.failBatch = true
				require.ErrorIs(t, s.runIdentityConversion(t.Context(), check), errIdentityWriterTestIO)
				require.Equal(t, before, identityWriterRows(t, s.db), "failed clear changed a durable row")
				require.Equal(t, "incomplete", s.IdentityIndexStatus().Outcome)
				fault.failBatch = false
				fault.afterWrite = func() error {
					rows := identityWriterRows(t, s.db)
					require.NotContains(t, rows, identityWithheldPrefix+keySuffix(op))
					require.NotContains(t, rows, identityNotCurrentPrefix+keySuffix(op))
					require.Contains(t, rows, identityHandlePrefix+identityHandleDigest(rec)+":"+string(mustIdentityOrder(t, writerRecord(t, s.writer, op).AdmittedAt, op)))
					return nil
				}
			}
			require.NoError(t, s.runIdentityConversion(t.Context(), check))
			status := s.IdentityIndexStatus()
			require.Equal(t, health.IdentityIndexReady, status.State)
			require.Equal(t, identityRecordRules, status.Rules)
			after := identityWriterRows(t, s.db)
			for key, body := range before {
				if strings.HasPrefix(key, identityRIDPrefix) || strings.HasPrefix(key, identityRVOPrefix) || strings.HasPrefix(key, identityGonePrefix) {
					require.Equal(t, body, after[key])
				}
			}
			if fence == "none" {
				require.Equal(t, 1, status.Cleared)
				require.Greater(t, writerRecord(t, s.writer, op).AdmittedAt, at)
			} else {
				require.Equal(t, before[identityWithheldPrefix+keySuffix(op)], after[identityWithheldPrefix+keySuffix(op)])
				require.Equal(t, 1, status.Withheld)
			}
			if fence == "outpoint" || fence == "revelation" {
				require.Equal(t, 1, status.ClearRefused)
				require.Equal(t, 1, status.Gone+status.Revocations)
			}
		})
	}
}

func mustIdentityOrder(t *testing.T, at int64, op *transaction.Outpoint) []byte {
	t.Helper()
	order, err := identityOrderKey(at, op)
	require.NoError(t, err)
	return order
}
