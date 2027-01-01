package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const identityTTopic = topics.IdentityTopicName
const identityTService = topics.IdentityLookupServiceName

// BRC-169 §4.5.
const identityTHandleType = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8="
const identityTDomain = "identity.example.test"
const identityTName = "Sample Name"

// ts-sdk 9e3ede6b, src/identity/types/index.ts, DEFAULT_IDENTITY_CLIENT_OPTIONS.
var identityTProtocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity"}
var identityTAnyone = wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}

type identityTFixture struct {
	subject, certifier       *wallet.CompletedProtoWallet
	subjectKey, certifierKey *ec.PublicKey
	certifierPrivate         *ec.PrivateKey
}

func newIdentityTFixture(t *testing.T) identityTFixture {
	t.Helper()
	subject, err := ec.NewPrivateKey()
	require.NoError(t, err)
	certifier, err := ec.NewPrivateKey()
	require.NoError(t, err)
	sw, err := wallet.NewCompletedProtoWallet(subject)
	require.NoError(t, err)
	cw, err := wallet.NewCompletedProtoWallet(certifier)
	require.NoError(t, err)
	return identityTFixture{sw, cw, subject.PubKey(), certifier.PubKey(), certifier}
}

func (f identityTFixture) certificate(t *testing.T, seed byte, reveal bool) *certificates.VerifiableCertificate {
	t.Helper()
	return f.certificateForHandle(t, seed, reveal, "sample")
}

func (f identityTFixture) certificateForHandle(t *testing.T, seed byte, reveal bool, handle string) *certificates.VerifiableCertificate {
	t.Helper()
	return f.certificateAt(t, seed, reveal, handle, identityTDomain, identityTPoint(overlaytest.FundingTx(), 0))
}

func (f identityTFixture) certificateAt(t *testing.T, seed byte, reveal bool, handle, domain string, revocation transaction.Outpoint) *certificates.VerifiableCertificate {
	t.Helper()
	fields := map[wallet.CertificateFieldNameUnder50Bytes]string{
		"handle": handle, "domain": domain, "userName": identityTName,
	}
	issuer := wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: f.certifierKey}
	encrypted, err := certificates.CreateCertificateFields(t.Context(), f.subject.ProtoWallet, issuer, fields, false, "")
	require.NoError(t, err)
	cert := certificates.VerifiableCertificate{Certificate: certificates.Certificate{
		Type: identityTHandleType, SerialNumber: wallet.StringBase64(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32))),
		Subject: *f.subjectKey, Certifier: *f.certifierKey,
		RevocationOutpoint: &revocation,
		Fields:             encrypted.CertificateFields,
	}}
	require.NoError(t, cert.Sign(t.Context(), f.certifier))
	if reveal {
		cert.Keyring, err = certificates.CreateKeyringForVerifier(t.Context(), f.subject.ProtoWallet,
			issuer, identityTAnyone, cert.Fields, []wallet.CertificateFieldNameUnder50Bytes{"handle", "domain", "userName"},
			encrypted.MasterKeyring, cert.SerialNumber, false, "")
		require.NoError(t, err)
		anyone, err := wallet.NewCompletedProtoWallet(nil)
		require.NoError(t, err)
		revealed, err := cert.DecryptFields(t.Context(), anyone, false, "")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"handle": handle, "domain": domain, "userName": identityTName}, revealed)
		cert.DecryptedFields = nil
	}
	return &cert
}

func (f identityTFixture) output(t *testing.T, certJSON []byte) *transaction.TransactionOutput {
	t.Helper()
	pd := pushdrop.PushDrop{Wallet: f.subject}
	lock, err := pd.Lock(t.Context(), [][]byte{certJSON}, identityTProtocol, "1", identityTAnyone, false, true, pushdrop.LockBefore)
	require.NoError(t, err)
	return &transaction.TransactionOutput{LockingScript: lock, Satoshis: 1}
}

func (f identityTFixture) tx(t *testing.T, seed byte, reveal bool) *transaction.Transaction {
	t.Helper()
	body, err := json.Marshal(f.certificate(t, seed, reveal))
	require.NoError(t, err)
	return overlaytest.SpendingTx(t, f.output(t, body))
}

func identityTPoint(tx *transaction.Transaction, index uint32) transaction.Outpoint {
	return transaction.Outpoint{Txid: *tx.TxID(), Index: index}
}

func identityTQuery(t *testing.T, query map[string]any) faultQuery {
	t.Helper()
	body, err := json.Marshal(query)
	require.NoError(t, err)
	return faultQuery{service: identityTService, body: body}
}

func identityTByPoint(t *testing.T, point transaction.Outpoint) faultQuery {
	t.Helper()
	return identityTQuery(t, map[string]any{"outpoint": point.String()})
}

func (f identityTFixture) bySubject(t *testing.T) faultQuery {
	t.Helper()
	return identityTQuery(t, map[string]any{"identityKey": hex.EncodeToString(f.subjectKey.Compressed())})
}

type identityTLegacyRow struct {
	tx                                             *transaction.Transaction
	at                                             int64
	score                                          int64
	indexes                                        []uint32
	corruptPrimary, corruptItem, noItem, protected bool
	callbackFailed                                 bool
}

func identityTLegacyDB(t *testing.T, dir string, f identityTFixture, rows ...identityTLegacyRow) {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(dir, "overlay"), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	store := anvilstorage.New(db)
	publicIndex := slices.ContainsFunc(rows, func(row identityTLegacyRow) bool { return row.protected })
	if publicIndex {
		// Activate before inserting the explicitly public and protected rows.
		require.NoError(t, store.InitializeProvenance(t.Context(), true))
	}
	for _, row := range rows {
		identityTLegacyInsert(t, db, f, row, publicIndex)
	}
}

// This fixture writer pins the v3.10.3 layout from storage/keys.go and
// lookups/identity.go at tag v3.10.3. Assertions use the daemon and engine interfaces.
func identityTLegacyInsert(t *testing.T, db *leveldb.DB, f identityTFixture, row identityTLegacyRow, publicIndex bool) {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(row.tx)
	require.NoError(t, err)
	txid := row.tx.TxID()
	body, err := anvilstorage.StorableBEEFBytes(beef, txid)
	require.NoError(t, err)
	indexes := row.indexes
	if len(indexes) == 0 {
		indexes = []uint32{0}
	}
	if row.score == 0 {
		row.score = 1_700_000_000
	}
	batch := new(leveldb.Batch)
	batch.Put([]byte("beef3:"+txid.String()), body)
	charge := (len(body) + len(indexes) - 1) / len(indexes)
	state := uint8(engine.MerkleStateUnmined)
	for hash, node := range beef.Transactions {
		if node.Transaction == nil {
			continue
		}
		proofBytes := 0
		if node.Transaction.MerklePath != nil {
			proofBytes = len(node.Transaction.MerklePath.Bytes())
		}
		size := binary.BigEndian.AppendUint64(nil, uint64(len(node.Transaction.Bytes())))
		size = binary.BigEndian.AppendUint64(size, uint64(proofBytes))
		batch.Put([]byte("gnsz3:"+hash.String()), size)
	}
	for _, index := range indexes {
		suffix := txid.String() + ":" + strconv.FormatUint(uint64(index), 10)
		primary, err := json.Marshal(map[string]any{
			"txid": txid.String(), "index": index, "topic": identityTTopic,
			"score": row.score, "merkleState": state, "bytes": charge, "ovh": true,
		})
		require.NoError(t, err)
		batch.Put([]byte("ovl3:"+identityTTopic+":"+suffix), primary)
		batch.Put(fmt.Appendf(nil, "txi3:%s:%s:%d", txid, identityTTopic, index), nil)
		batch.Put(fmt.Appendf(nil, "mst3:%s:%d:%s", identityTTopic, state, suffix), nil)
		scoreSuffix := fmt.Sprintf("%s:%016x:%s", identityTTopic, math.Float64bits(float64(row.score)), suffix)
		batch.Put([]byte("topi3:"+scoreSuffix), nil)
		switch {
		case row.protected:
			batch.Put([]byte("prot3:"+identityTTopic+":"+suffix), nil)
		case publicIndex:
			batch.Put([]byte("pub3:"+scoreSuffix), nil)
		}
	}
	if !row.callbackFailed {
		batch.Put([]byte("appl3:"+identityTTopic+":"+txid.String()), nil)
	}
	require.NoError(t, db.Write(batch, nil))
	subject := hex.EncodeToString(f.subjectKey.Compressed())
	certifier := hex.EncodeToString(f.certifierKey.Compressed())
	for _, index := range indexes {
		suffix := row.tx.TxID().String() + ":" + strconv.FormatUint(uint64(index), 10)
		if row.corruptPrimary {
			require.NoError(t, db.Put([]byte("ovl3:"+identityTTopic+":"+suffix), []byte("invalid JSON"), nil))
		}
		if row.callbackFailed || row.noItem {
			continue
		}
		record := map[string]any{
			"identity_key": subject, "certifier_key": certifier,
			"cert_type": identityTHandleType, "admitted_at": row.at,
		}
		wire := pushdrop.Decode(row.tx.Outputs[index].LockingScript)
		require.NotNil(t, wire)
		require.NotEmpty(t, wire.Fields)
		var cert struct {
			SerialNumber string `json:"serialNumber"`
		}
		require.NoError(t, json.Unmarshal(wire.Fields[0], &cert))
		if cert.SerialNumber != "" {
			record["serial_number"] = cert.SerialNumber
		}
		body, err := json.Marshal(record)
		require.NoError(t, err)
		if row.corruptItem {
			body = []byte("invalid JSON")
		}
		batch := new(leveldb.Batch)
		batch.Put(identityTLegacyItemKey(identityTPoint(row.tx, index)), body)
		batch.Put([]byte("lk_identity:key:"+subject+":"+suffix), nil)
		batch.Put([]byte("lk_identity:crt:"+certifier+":"+suffix), nil)
		require.NoError(t, db.Write(batch, nil))
	}
}

func identityTLegacyItemKey(point transaction.Outpoint) []byte {
	return fmt.Appendf(nil, "lk_identity:item:%s:%d", point.Txid.String(), point.Index)
}

func identityTLegacyCorruptItem(t *testing.T, db *leveldb.DB, point transaction.Outpoint) {
	t.Helper()
	require.NoError(t, db.Put(identityTLegacyItemKey(point), []byte("invalid JSON"), nil))
}

func identityTPoints(tx *transaction.Transaction) []uint32 {
	return slices.Collect(func(yield func(uint32) bool) {
		for i := range tx.Outputs {
			if !yield(uint32(i)) {
				return
			}
		}
	})
}

func identityTConnective(t *testing.T, body []byte, object, key string, v any) []byte {
	t.Helper()
	value, err := json.Marshal(v)
	require.NoError(t, err)
	prefix := []byte("{")
	if object != "" {
		prefix = []byte(fmt.Sprintf("%q:{", object))
	}
	require.Contains(t, string(body), string(prefix))
	// Put an alternate value first, leaving the signed last value intact.
	return bytes.Replace(body, prefix, append(bytes.Clone(prefix), fmt.Appendf(nil, "%q:%s,", key, value)...), 1)
}

func TestIdentityTFixture(t *testing.T) {
	f := newIdentityTFixture(t)
	tx := f.tx(t, 1, true)
	wire := pushdrop.Decode(tx.Outputs[0].LockingScript)
	require.NotNil(t, wire)
	require.Len(t, wire.Fields, 2)
	var cert certificates.VerifiableCertificate
	require.NoError(t, json.Unmarshal(wire.Fields[0], &cert))
	require.NoError(t, cert.Verify(t.Context()))
	anyone, err := wallet.NewCompletedProtoWallet(nil)
	require.NoError(t, err)
	sig, err := ec.ParseSignature(wire.Fields[1])
	require.NoError(t, err)
	checked, err := anyone.VerifySignature(t.Context(), wallet.VerifySignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 1, Protocol: "identity"}, KeyID: "1",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: f.subjectKey}},
		Data: wire.Fields[0], Signature: sig,
	}, "")
	require.NoError(t, err)
	require.True(t, checked.Valid)
	got, err := cert.DecryptFields(t.Context(), anyone, false, "")
	require.NoError(t, err)
	require.Equal(t, identityTName, got["userName"])
}

// Resolve fixtures keep the two outputs separate. BRC-169 §4.1 check 5
// requires an unspent revocation outpoint, which the certifier can later spend.
func (f identityTFixture) resolveFunding(t *testing.T, count int) *transaction.Transaction {
	t.Helper()
	address, err := script.NewAddressFromPublicKey(f.certifierKey, true)
	require.NoError(t, err)
	lock, err := p2pkh.Lock(address)
	require.NoError(t, err)
	outputs := make([]*transaction.TransactionOutput, 0, count*2)
	for range count {
		outputs = append(outputs, &transaction.TransactionOutput{LockingScript: lock, Satoshis: 500},
			&transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}, Satoshis: 500})
	}
	return overlaytest.SpendingTx(t, outputs...)
}

func (f identityTFixture) resolveToken(t *testing.T, funding *transaction.Transaction, slot uint32, handle, domain string, advert bool) *transaction.Transaction {
	t.Helper()
	body, err := json.Marshal(f.certificateAt(t, byte(slot), true, handle, domain, identityTPoint(funding, slot*2)))
	require.NoError(t, err)
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(funding, slot*2+1, nil)
	tx.Inputs[0].UnlockingScript = &script.Script{}
	tx.AddOutput(f.output(t, body))
	if advert {
		// ts-sdk MessageBoxClient.ts, anointHost (1553).
		pd := pushdrop.PushDrop{Wallet: f.subject}
		lock, err := pd.Lock(t.Context(), [][]byte{f.subjectKey.Compressed(), []byte(identityTMessageBox)},
			wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "messagebox advertisement"},
			"1", identityTAnyone, true, true, pushdrop.LockBefore)
		require.NoError(t, err)
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	}
	return tx
}

func (f identityTFixture) revoke(t *testing.T, funding *transaction.Transaction, slot uint32) *transaction.Transaction {
	t.Helper()
	flag := sighash.All
	flags := chainnet.Active().ScriptHeights.BlockValidationFlags(identityTFundingHeight, identityTSpendHeight)
	if flags.HasFlag(scriptflag.EnableSighashForkID) {
		flag = sighash.AllForkID
	}
	unlock, err := p2pkh.Unlock(f.certifierPrivate, &flag)
	require.NoError(t, err)
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(funding, slot*2, unlock)
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}, Satoshis: 1})
	require.NoError(t, tx.Sign())
	return tx
}
