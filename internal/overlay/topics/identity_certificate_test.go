package topics

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var identityPublisherVectors = []struct {
	name, locale, order string
	verdict             Verdict
}{
	// D-3.0-4 documents this profile boundary. The pinned SDK verifies both
	// certificates in the issuer's locale, while Anvil refuses those orders.
	{"d-3.0-4-profile-boundary-unicode-en-us", "en-US", "display,ℏ,ḥ", Verdict{Kind: Refused, Code: "cert_signature"}},
	{"d-3.0-4-profile-boundary-danish-aa", "da-DK", "display,hidden,aa", Verdict{Kind: Refused, Code: "cert_signature"}},
	{"handle-en-us", "en-US", "domain,handle", Verdict{Kind: Admit}},
	{"handle-da-dk", "da-DK", "domain,handle", Verdict{Kind: Admit}},
	{"lowercase", "en-US", "alpha,beta,zeta", Verdict{Kind: Admit}},
	// BRC-52 §Primitive Types requires a 32-byte certificate type identifier.
	{"short-type", "en-US", "display,hidden,label", Verdict{Kind: Refused, Code: "cert_signature"}},
	{"repeated-fields", "en-US", "display,hidden,label", Verdict{Kind: Admit}},
	{"repeated-keyring", "en-US", "display,hidden,label", Verdict{Kind: Admit}},
}

func TestIdentityCertificatePublisherVectors(t *testing.T) {
	for _, vector := range identityPublisherVectors {
		t.Run(vector.name, func(t *testing.T) {
			tx := readIdentityWireFixture(t, vector.name)
			raw, err := os.ReadFile("testdata/identity/" + vector.name + ".json")
			require.NoError(t, err)
			// The pinned SDK generator writes this result after verifying the
			// published bytes. Bind the result to the exact transaction.
			var sdk struct {
				TxID, Locale, Type  string
				CertificateVerified bool
				FieldOrder          []string
				Revealed            map[string]string
			}
			require.NoError(t, json.Unmarshal(raw, &sdk))
			require.Equal(t, tx.TxID().String(), sdk.TxID)
			require.Equal(t, vector.locale, sdk.Locale)
			require.True(t, sdk.CertificateVerified)
			require.Equal(t, strings.Split(vector.order, ","), sdk.FieldOrder)

			if vector.name == "short-type" {
				require.Equal(t, "AQ==", sdk.Type)
			}
			if member, repeated := strings.CutPrefix(vector.name, "repeated-"); repeated {
				payload := identityPushDropFields(tx.Outputs[0])[0]
				require.Equal(t, 2, bytes.Count(payload, []byte(`"`+member+`":{`)))
			}
			checked, verdict := CheckIdentityOutput(t.Context(), tx, 0)
			require.Equal(t, vector.verdict, verdict)
			if verdict.Kind == Admit {
				require.Equal(t, sdk.Revealed, checked.Revealed)
				require.Len(t, checked.Cert.Fields, len(sdk.FieldOrder))
				require.Len(t, checked.Cert.Keyring, len(sdk.Revealed))
			}
		})
	}
}

func readIdentityWireFixture(t *testing.T, name string) *transaction.Transaction {
	t.Helper()
	raw, err := os.ReadFile("testdata/identity/" + name + ".hex")
	require.NoError(t, err)
	tx, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	return tx
}

func TestIdentityCertificateWire(t *testing.T) {
	for _, tc := range []struct {
		name, revealed string
	}{
		{"label", "label"},
		{"zero-type", "revealed"},
		{"mixed-order", "mixed-order"},
		{"truncated-utf8", "revealed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := readIdentityWireFixture(t, tc.name)
			raw, err := os.ReadFile("testdata/identity/" + tc.revealed + ".json")
			require.NoError(t, err)
			var want map[string]string
			require.NoError(t, json.Unmarshal(raw, &want))

			checked, verdict := CheckIdentityOutput(t.Context(), tx, 0)
			require.Equal(t, Verdict{Kind: Admit}, verdict)
			require.Equal(t, want, checked.Revealed)
			entry, err := ParseIdentityOutput(t.Context(), tx.Outputs[0].LockingScript.Bytes())
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Equal(t, checked.Subject, entry.IdentityKey)
			require.Equal(t, checked.Type, entry.CertType)

			if tc.name == "truncated-utf8" {
				// The generator checked these bytes with Utils.toUTF8 at ts-sdk 9e3ede6b.
				require.Contains(t, string(identityPushDropFields(tx.Outputs[0])[0]), "\xe2\x82\"")
				require.Contains(t, checked.Cert.Fields, wallet.CertificateFieldNameUnder50Bytes("\uFFFD"))
			}
		})
	}
	for _, name := range []string{"neither-order", "duplicate-field"} {
		t.Run(name, func(t *testing.T) {
			// The subject re-signs the payload after changing signed certificate
			// fields. Require the unmodified ordering profile to admit.
			control := readIdentityWireFixture(t, "mixed-order")
			_, verdict := CheckIdentityOutput(t.Context(), control, 0)
			assert.Equal(t, Verdict{Kind: Admit}, verdict, "mixed-order control")
			tx := readIdentityWireFixture(t, name)
			checked, verdict := CheckIdentityOutput(t.Context(), tx, 0)
			require.Equal(t, Verdict{Kind: Refused, Code: "cert_signature"}, verdict)
			require.Nil(t, checked)
			_, err := ParseIdentityOutput(t.Context(), tx.Outputs[0].LockingScript.Bytes())
			require.Error(t, err)
		})
	}
	for _, fixture := range identityCheckFixtures(t) {
		if strings.HasSuffix(fixture.name, "-bom") {
			t.Run(fixture.name, func(t *testing.T) { assertIdentityVerdicts(t, fixture) })
		}
	}
}
