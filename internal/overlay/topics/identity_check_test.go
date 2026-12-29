package topics

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func readPublishedIdentity(t *testing.T) (*transaction.Transaction, map[string]string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/identity/published.hex")
	require.NoError(t, err)
	tx, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	fieldJSON, err := os.ReadFile("testdata/identity/revealed.json")
	require.NoError(t, err)
	var revealed map[string]string
	require.NoError(t, json.Unmarshal(fieldJSON, &revealed))
	return tx, revealed
}

func TestIdentityCheck1Publisher(t *testing.T) {
	tx, want := readPublishedIdentity(t)
	checked, verdict := CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, Verdict{Kind: Admit}, verdict)
	require.Equal(t, want, checked.Revealed)
	require.Equal(t, want, checked.Cert.DecryptedFields)
	require.Contains(t, checked.Cert.Fields, wallet.CertificateFieldNameUnder50Bytes("hidden"))
	require.NotContains(t, checked.Revealed, "hidden")

	manager := NewIdentityTopicManager()
	got, err := manager.AdmitContext(t.Context(), tx.Bytes(), make([]anviloverlay.AdmittedOutput, 2))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, []int{0}, got.OutputsToAdmit)
	require.Equal(t, []int{0, 1}, got.CoinsRemoved)
	require.Nil(t, got.CoinsToRetain)
	var metadata struct {
		IdentityEntry
		RevocationOutpoint string            `json:"revocation_outpoint"`
		Revealed           map[string]string `json:"revealed"`
	}
	require.NoError(t, json.Unmarshal(got.OutputMetadata[0], &metadata))
	require.Equal(t, checked.Subject, metadata.IdentityKey)
	require.Equal(t, checked.Certifier, metadata.CertifierKey)
	require.Equal(t, checked.Type, metadata.CertType)
	require.Equal(t, checked.SerialNumber, metadata.SerialNumber)
	require.Equal(t, checked.RevocationOutpoint, metadata.RevocationOutpoint)
	require.Equal(t, want, metadata.Revealed)
}

type identityCheckFixture struct {
	name string
	tx   *transaction.Transaction
	want []Verdict
}

func identityCheckFixtures(t *testing.T) []identityCheckFixture {
	t.Helper()
	ctx := t.Context()
	subject, certifier := identityTestKeys(t)
	sw, err := wallet.NewCompletedProtoWallet(subject)
	require.NoError(t, err)
	cw, err := wallet.NewCompletedProtoWallet(certifier)
	require.NoError(t, err)
	issuer := wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: certifier.PubKey()}
	anyone := wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	base := makeIdentityCert(t, subject, certifier)
	encrypted, err := certificates.CreateCertificateFields(ctx, sw.ProtoWallet, issuer,
		map[wallet.CertificateFieldNameUnder50Bytes]string{"display": "Sample café"}, false, "")
	require.NoError(t, err)
	base.Fields = encrypted.CertificateFields
	base.Signature = nil
	require.NoError(t, base.Sign(ctx, cw))
	keys, err := certificates.CreateKeyringForVerifier(ctx, sw.ProtoWallet, issuer, anyone, base.Fields,
		[]wallet.CertificateFieldNameUnder50Bytes{"display"}, encrypted.MasterKeyring, base.SerialNumber, false, "")
	require.NoError(t, err)

	encode := func(value any) []byte {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		return data
	}
	lock := func(w *wallet.CompletedProtoWallet, sign bool, fields ...[]byte) *transaction.TransactionOutput {
		pd := pushdrop.PushDrop{Wallet: w}
		s, err := pd.Lock(ctx, fields, wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "identity"},
			"1", anyone, true, sign, pushdrop.LockBefore)
		require.NoError(t, err)
		return &transaction.TransactionOutput{LockingScript: s, Satoshis: 1}
	}
	published := func(fields ...[]byte) *transaction.TransactionOutput {
		return lock(sw, true, fields...)
	}
	withKeys := func(cert *certificates.Certificate, keyring any) []byte {
		var members map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(encode(cert), &members))
		members["keyring"] = encode(keyring)
		return encode(members)
	}
	replaceMember := func(body []byte, name string, value any) []byte {
		var members map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &members))
		members[name] = encode(value)
		return encode(members)
	}
	admitted := withKeys(base, keys)
	badSignature := *base
	badSignature.Signature = bytes.Clone(base.Signature)
	badSignature.Signature[len(badSignature.Signature)-1] ^= 1
	noFields := *base
	noFields.Fields, noFields.Signature = nil, nil
	require.NoError(t, noFields.Sign(ctx, cw))
	absentFields := bytes.Replace(withKeys(&noFields, keys), []byte(`"fields":null,`), nil, 1)
	require.NotContains(t, string(absentFields), `"fields"`)
	manyFields := *base
	manyFields.Signature = nil
	manyFields.Fields = make(map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64)
	manyKeys := map[string]string{}
	for i := range 65 {
		name := fmt.Sprintf("field%02d", i)
		manyFields.Fields[wallet.CertificateFieldNameUnder50Bytes(name)] = "AA=="
		if i < 33 {
			manyKeys[name] = "AA=="
		}
	}
	require.NoError(t, manyFields.Sign(ctx, cw))

	plainScript := script.Script{script.OpTRUE}
	nonPushDrop := &transaction.TransactionOutput{LockingScript: &plainScript, Satoshis: 1}
	// The uncompressed encodings represent the same keys.
	uncompressed := hex.EncodeToString(subject.PubKey().Uncompressed())
	certifierUncompressed := hex.EncodeToString(certifier.PubKey().Uncompressed())
	missingField := map[string]wallet.StringBase64{"absent": keys["display"]}
	extraPushes := make([][]byte, 64)
	extraPushes[0] = admitted
	for i := 1; i < len(extraPushes); i++ {
		extraPushes[i] = []byte{0x42}
	}
	oversized := append(bytes.Clone(admitted), bytes.Repeat([]byte{' '}, 65537-len(admitted))...)
	validOutput := published(admitted)
	invalidObject := published([]byte(`{"subject":null}`))
	notObject := published([]byte("[]"))
	refuse := func(code string) Verdict { return Verdict{Kind: Refused, Code: code} }
	skip := Verdict{Kind: NotIdentity}
	admit := Verdict{Kind: Admit}
	var fixtures []identityCheckFixture
	add := func(name string, out *transaction.TransactionOutput, want Verdict) {
		fixtures = append(fixtures, identityCheckFixture{name, overlaytest.SpendingTx(t, out), []Verdict{want}})
	}
	add("certificate-identifier-width-control", validOutput, admit)
	for _, member := range []string{"type", "serialNumber"} {
		for _, tc := range []struct {
			name, value string
			want        Verdict
		}{
			{"1-byte", "AQ==", refuse("cert_signature")},
			{"31-bytes", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 31)), refuse("cert_signature")},
			// Both SDKs decode these to the same 32 bytes and verify them.
			{"nonzero-pad-bits", strings.TrimSuffix(placeholder32(1), "E=") + "F=", admit},
			{"leading-newline", "\n" + placeholder32(1), admit},
			{"trailing-lf", placeholder32(1) + "\n", admit},
			{"trailing-cr", placeholder32(1) + "\r", admit},
		} {
			cert := *base
			if member == "type" {
				cert.Type = wallet.StringBase64(tc.value)
			} else {
				cert.SerialNumber = wallet.StringBase64(tc.value)
			}
			cert.Signature = nil
			require.NoError(t, cert.Sign(ctx, cw))
			keys, err := certificates.CreateKeyringForVerifier(ctx, sw.ProtoWallet, issuer, anyone, cert.Fields,
				[]wallet.CertificateFieldNameUnder50Bytes{"display"}, encrypted.MasterKeyring, cert.SerialNumber, false, "")
			require.NoError(t, err)
			add(member+"-"+tc.name, published(withKeys(&cert, keys)), tc.want)
		}
		// The SDK cannot issue these values. Change the certificate JSON
		// before the subject signs and publishes the output.
		long := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 33))
		add(member+"-33-bytes", published(replaceMember(admitted, member, long)), refuse("cert_signature"))
		invalid := "!" + placeholder32(1)[1:]
		add(member+"-invalid-base64", published(replaceMember(admitted, member, invalid)), refuse("cert_signature"))
	}
	add("field-signer", lock(cw, true, admitted), refuse("field_signature"))
	add("empty-keyring", published(withKeys(base, map[string]string{})), refuse("no_revealed_fields"))
	add("absent-keyring", published(encode(base)), refuse("no_revealed_fields"))
	add("null-keyring", published(withKeys(base, nil)), refuse("no_revealed_fields"))
	add("null-fields", published(withKeys(&noFields, keys)), refuse("no_revealed_fields"))
	add("absent-fields", published(absentFields), refuse("no_revealed_fields"))
	add("keyring-decrypt", published(withKeys(base, map[string]string{"display": "invalid"})), refuse("keyring_decrypt"))
	add("keyring-missing-field", published(withKeys(base, missingField)), refuse("keyring_decrypt"))
	add("altered-certificate-signature", published(withKeys(&badSignature, keys)), refuse("cert_signature"))
	add("33-keyring-entries", published(withKeys(base, manyKeys)), refuse("keyring_size"))
	add("65-certificate-fields", published(withKeys(&manyFields, nil)), refuse("keyring_size"))
	add("65-pushdrop-fields", published(extraPushes...), refuse("field_count"))
	add("oversized-field0", published(oversized), refuse("field0_size"))

	add("non-pushdrop", nonPushDrop, skip)
	add("single-field", lock(sw, false, admitted), skip)
	add("not-json", published([]byte("bad JSON")), skip)
	add("json-array", notObject, skip)
	add("json-null", published([]byte("null")), skip)
	add("wrong-json-type", published(replaceMember(admitted, "keyring", false)), skip)
	add("null-subject", published(replaceMember(admitted, "subject", nil)), skip)
	add("uncompressed-subject", published(replaceMember(admitted, "subject", uncompressed)), skip)
	add("null-certifier", published(replaceMember(admitted, "certifier", nil)), skip)
	add("uncompressed-certifier", published(replaceMember(admitted, "certifier", certifierUncompressed)), skip)

	// Duplicate objects replace their prior value. Invalid first values in a
	// nested object must also disappear before decoding the typed certificate.
	duplicateSubject := append([]byte(`{"subject":false,`), admitted[1:]...)
	add("duplicate-subject", published(duplicateSubject), admit)
	duplicateFields := append([]byte(`{"fields":{"extra":"AA=="},`), admitted[1:]...)
	add("duplicate-fields-object", published(duplicateFields), admit)
	duplicateRing := append([]byte(`{"keyring":{"extra":"AA=="},`), admitted[1:]...)
	add("duplicate-keyring-object", published(duplicateRing), admit)
	nestedField := bytes.Replace(admitted, []byte(`"fields":{"display":`), []byte(`"fields":{"display":false,"display":`), 1)
	require.NotEqual(t, admitted, nestedField)
	add("duplicate-field", published(nestedField), admit)
	nestedRing := bytes.Replace(admitted, []byte(`"keyring":{"display":`), []byte(`"keyring":{"display":false,"display":`), 1)
	require.NotEqual(t, admitted, nestedRing)
	add("duplicate-key", published(nestedRing), admit)
	invalidUTF := *base
	invalidUTF.Fields = map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{"\uFFFD": "AA=="}
	invalidUTF.Signature = nil
	require.NoError(t, invalidUTF.Sign(ctx, cw))
	badUTF := bytes.Replace(encode(&invalidUTF), []byte("\uFFFD"), []byte{0xff}, 1)
	require.NotEqual(t, encode(&invalidUTF), badUTF)
	add("invalid-utf8", published(badUTF), refuse("no_revealed_fields"))
	withBOM := published(append([]byte("\xef\xbb\xbf"), admitted...))
	add("leading-bom", withBOM, admit)

	firstEight := []*transaction.TransactionOutput{validOutput, validOutput, validOutput, validOutput,
		validOutput, validOutput, validOutput, validOutput}
	sameVerdict := func(n int, verdict Verdict) []Verdict {
		values := make([]Verdict, n)
		for i := range values {
			values[i] = verdict
		}
		return values
	}
	txRefused := refuse("tx_identity_outputs")
	fixtures = append(fixtures,
		identityCheckFixture{"nine-identity-shapes", overlaytest.SpendingTx(t, append(firstEight, validOutput)...), sameVerdict(9, txRefused)},
		identityCheckFixture{"oversubscribed-with-nonidentity", overlaytest.SpendingTx(t, append(firstEight, invalidObject, nonPushDrop)...), sameVerdict(10, txRefused)},
		identityCheckFixture{"ninth-not-identity-shaped", overlaytest.SpendingTx(t, append(firstEight, notObject)...), append(sameVerdict(8, admit), skip)},
		identityCheckFixture{"ninth-with-bom", overlaytest.SpendingTx(t, append(firstEight, withBOM)...), sameVerdict(9, txRefused)},
	)
	tx, _ := readPublishedIdentity(t)
	fixtures = append(fixtures, identityCheckFixture{"publisher", tx, []Verdict{admit}})
	for _, name := range []string{"label", "zero-type", "mixed-order", "truncated-utf8"} {
		fixtures = append(fixtures, identityCheckFixture{name, readIdentityWireFixture(t, name), []Verdict{admit}})
	}
	for _, name := range []string{"neither-order", "duplicate-field"} {
		fixtures = append(fixtures, identityCheckFixture{"publisher-" + name, readIdentityWireFixture(t, name), []Verdict{refuse("cert_signature")}})
	}
	for _, vector := range identityPublisherVectors {
		fixtures = append(fixtures, identityCheckFixture{vector.name, readIdentityWireFixture(t, vector.name), []Verdict{vector.verdict}})
	}
	return fixtures
}

func TestIdentityCheck2Refusals(t *testing.T) {
	for _, f := range identityCheckFixtures(t) {
		if !slicesContainKind(f.want, Refused) && f.name != "ninth-not-identity-shaped" {
			continue
		}
		t.Run(f.name, func(t *testing.T) { assertIdentityVerdicts(t, f) })
	}
}

func TestIdentityCheck3NonIdentity(t *testing.T) {
	for _, f := range identityCheckFixtures(t) {
		if len(f.want) == 1 && f.want[0].Kind == NotIdentity {
			t.Run(f.name, func(t *testing.T) { assertIdentityVerdicts(t, f) })
		}
	}
}

func TestIdentityCheck4DuplicateNames(t *testing.T) {
	for _, f := range identityCheckFixtures(t) {
		if strings.HasPrefix(f.name, "duplicate-") || strings.HasPrefix(f.name, "repeated-") {
			t.Run(f.name, func(t *testing.T) { assertIdentityVerdicts(t, f) })
		}
	}
}

func TestIdentityCheck5Determinism(t *testing.T) {
	for _, f := range identityCheckFixtures(t) {
		t.Run(f.name, func(t *testing.T) {
			var logs bytes.Buffer
			manager := NewIdentityTopicManager(WithLogger(slog.New(slog.NewJSONHandler(&logs,
				&slog.HandlerOptions{Level: slog.LevelDebug}))))
			got, err := manager.AdmitContext(t.Context(), f.tx.Bytes(), nil)
			require.NoError(t, err)
			managerVerdicts := make([]Verdict, len(f.want))
			for i := range managerVerdicts {
				managerVerdicts[i] = Verdict{Kind: NotIdentity}
			}
			if got != nil {
				for _, i := range got.OutputsToAdmit {
					managerVerdicts[i] = Verdict{Kind: Admit}
				}
			}
			for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
				if line == "" {
					continue
				}
				var attrs map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(line), &attrs))
				if string(attrs["msg"]) != `"overlay: skipped output during topic admission"` {
					require.Len(t, attrs, 4)
					require.JSONEq(t, `"WARN"`, string(attrs["level"]))
					continue
				}
				// The skip line carries the topic and output position only (no
				// reason text, by the log privacy rule), so the manager's verdict
				// kind is observed here and the codes through the shared check.
				require.Len(t, attrs, 5)
				require.JSONEq(t, `"DEBUG"`, string(attrs["level"]))
				require.JSONEq(t, `"tm_identity"`, string(attrs["topic"]))
				i, err := strconv.Atoi(string(attrs["output"]))
				require.NoError(t, err)
				require.Equal(t, Refused, f.want[i].Kind, "output %d was skipped as refused", i)
				managerVerdicts[i] = Verdict{Kind: Refused, Code: f.want[i].Code}
			}
			require.Equal(t, f.want, managerVerdicts)
			assertIdentityVerdicts(t, f)
			roundTrip, err := transaction.NewTransactionFromBytes(f.tx.Bytes())
			require.NoError(t, err)
			assertIdentityVerdicts(t, identityCheckFixture{f.name, roundTrip, managerVerdicts})
		})
	}
}

func TestIdentityCheck6Documentation(t *testing.T) {
	source, err := os.ReadFile("identity.go")
	require.NoError(t, err)
	require.NotContains(t, string(source), "Why no DecryptFields check?")
	doc := NewIdentityTopicManager().GetDocumentation()
	require.NotContains(t, doc, "the client wallet does the public-attribute decryption")
	require.Regexp(t, regexp.MustCompile(`subject.*signature.*certifier.*signature.*publicly revealed`), doc)
	require.Contains(t, doc, "Certificate field order")
	require.Contains(t, doc, "UTF-8 byte order or CLDR root order")
	require.Contains(t, doc, "lowercase ASCII")
	require.Contains(t, doc, "cert_signature")
	require.Contains(t, doc, "Field Encoding and Historical Ordering")
}

func assertIdentityVerdicts(t *testing.T, f identityCheckFixture) {
	t.Helper()
	for i, want := range f.want {
		checked, got := CheckIdentityOutput(t.Context(), f.tx, uint32(i))
		require.Equal(t, want, got, "output %d", i)
		if want.Kind == Admit {
			require.NotNil(t, checked)
		} else {
			require.Nil(t, checked)
		}
	}
}

func slicesContainKind(verdicts []Verdict, kind VerdictKind) bool {
	for _, verdict := range verdicts {
		if verdict.Kind == kind {
			return true
		}
	}
	return false
}
