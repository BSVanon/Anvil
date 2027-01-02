package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func identityTDuplicatesResolver(t *testing.T) error {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 4)
	for i, name := range []string{"top-level", "fields", "keyring", "keyring-last-invalid"} {
		t.Run(name, func(t *testing.T) {
			slot := uint32(i + 1)
			point := identityTPoint(f.funding, slot*2)
			cert := f.certificateAt(t, byte(slot), true, name, identityTDomain, point)
			body, err := json.Marshal(cert)
			require.NoError(t, err)
			switch name {
			case "top-level":
				body = identityTConnective(t, body, "", "serialNumber", "alternate")
			case "fields":
				body = identityTConnective(t, body, "fields", "handle", "alternate")
			case "keyring":
				body = identityTConnective(t, body, "keyring", "handle", "alternate")
			case "keyring-last-invalid":
				key, err := json.Marshal(cert.Keyring["handle"])
				require.NoError(t, err)
				member := append([]byte(`"handle":`), key...)
				require.Contains(t, string(body), string(member))
				body = bytes.Replace(body, member, append(bytes.Clone(member), []byte(`,"handle":"invalid"`)...), 1)
			}

			key := hex.EncodeToString(f.subjectKey.Compressed())
			tx := transaction.NewTransaction()
			tx.AddInputFromTx(f.funding, slot*2+1, nil)
			tx.Inputs[0].UnlockingScript = &script.Script{}
			tx.AddOutput(f.output(t, body))
			if name == "keyring-last-invalid" {
				identityTRefusedResolverDuplicate(t, f, name, tx, cert, key)
				return
			}
			tx.AddOutput(identityTResolverAdvertOutput(t, f.subject, f.subjectKey.Compressed()))
			advertTopic := topics.MessageBoxTopicName
			steak, err := f.n.submit(t.Context(), tx, []string{identityTTopic, advertTopic}, engine.SubmitModeHistorical, false, nil)
			require.NoError(t, err)
			require.True(t, faultAdmitted(steak, identityTTopic, 0))
			require.True(t, faultAdmitted(steak, advertTopic, 1))
			identityTAwaitResolverAdverts(f, key)
			start := len(f.spendCalls())
			r := identityTBuildNodeResolver(f, nil)
			privateBefore, nonconformingBefore := r.DropCounts()
			got := identityTResolveResultAt(f, r, name)
			privateAfter, nonconformingAfter := r.DropCounts()
			require.Equal(t, uint64(0), privateAfter-privateBefore, "accepted row must not count as a private drop")
			require.Equal(t, uint64(0), nonconformingAfter-nonconformingBefore, "accepted row must not count as a nonconforming drop")
			require.Equal(t, handles.OutcomeFound, got.Outcome, "reason %s", got.Reason)
			require.Equal(t, identityTPoint(tx, 0).String(), got.Binding.CertificateOutpoint)
			require.Equal(t, point.String(), got.Binding.RevocationOutpoint)
			require.Equal(t, key, got.Binding.IdentityKey)
			require.EqualValues(t, 2, got.Evidence.Revocation.Agreeing)
			calls := f.spendCalls()[start:]
			require.Len(t, calls, 2)
			for _, call := range calls {
				require.Equal(t, point.String(), call.point)
			}
		})
	}
	return nil
}

func identityTRefusedResolverDuplicate(t *testing.T, f *identityTResolveFixture, handle string, tx *transaction.Transaction, cert *certificates.VerifiableCertificate, key string) {
	t.Helper()
	db := f.n.rt.overlayDir.DB()
	identityTLegacyInsert(t, db, f.identityTFixture, identityTLegacyRow{tx: tx, noItem: true}, false)
	point := identityTPoint(tx, 0)
	suffix := fmt.Sprintf("%s:%d", point.Txid.String(), point.Index)
	digest := sha256.Sum256([]byte(f.certifierID() + "\x00" + handles.CertificateType + "\x00" + handle + "\x00" + identityTDomain))
	const at = 1_700_000_000
	body, err := json.Marshal(map[string]any{
		"v": 2, "rules": 1, "identity_key": key, "certifier_key": f.certifierID(), "cert_type": cert.Type,
		"serial_number": cert.SerialNumber, "revocation_outpoint": cert.RevocationOutpoint.String(),
		"fields":         map[string]string{"handle": handle, "domain": identityTDomain, "userName": identityTName},
		"fields_omitted": []string{}, "admitted_at": at, "tiebreak": suffix,
	})
	require.NoError(t, err)
	// Preserve the paired index evidence from the conforming certificate so
	// the refused bytes are reached at the resolver's focus check.
	rid, err := topics.IdentityRevelationID(cert)
	require.NoError(t, err)
	batch := new(leveldb.Batch)
	batch.Put([]byte("lk_identity:item:"+suffix), body)
	batch.Put(fmt.Appendf(nil, "lk_identity:v2:hnd:%x:%016x:%s", digest, math.MaxInt64-at, suffix), nil)
	batch.Put([]byte("lk_identity:v2:rid:"+suffix), fmt.Appendf(nil, "%x", rid))
	batch.Put(fmt.Appendf(nil, "lk_identity:v2:rvo:%x:%s", rid, suffix), nil)
	require.NoError(t, db.Write(batch, nil))

	var reads atomic.Int32
	r := identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
		deps.ReadFocus = func(_ context.Context, snap storage.FocusView, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
			if *op == point {
				reads.Add(1)
			}
			return storage.ReadFocusView(snap, topic, op, opts)
		}
	})
	start := len(f.spendCalls())
	privateBefore, nonconformingBefore := r.DropCounts()
	got := identityTResolveResultAt(f, r, handle)
	privateAfter, nonconformingAfter := r.DropCounts()
	require.Equal(t, handles.OutcomeUnavailable, got.Outcome)
	require.Equal(t, handles.ReasonPeersUnconfirmed, got.Reason)
	require.EqualValues(t, 1, reads.Load(), "refused row must reach D4")
	_, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Verdict{Kind: topics.Refused, Code: "keyring_decrypt"}, verdict)
	require.Len(t, f.spendCalls(), start)
	require.Equal(t, uint64(0), privateAfter-privateBefore, "refused row must not count as a private drop")
	require.Equal(t, uint64(1), nonconformingAfter-nonconformingBefore, "refused row must count as one nonconforming drop")
}
