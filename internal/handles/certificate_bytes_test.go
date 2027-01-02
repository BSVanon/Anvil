package handles_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/stretchr/testify/require"
)

var certificateVectors = []string{"handle-en-us", "handle-da-dk", "handle-username"}

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	return body
}

func handleCertificateFixture(t *testing.T, name string) (*topics.CheckedIdentity, []byte) {
	t.Helper()
	base := "../overlay/topics/testdata/identity/" + name
	tx, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(readFixture(t, base+".hex"))))
	require.NoError(t, err)
	checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Verdict{Kind: topics.Admit}, verdict)
	return checked, pushdrop.Decode(tx.Outputs[0].LockingScript).Fields[0]
}

func TestHandleCertificateBytes(t *testing.T) {
	for _, name := range certificateVectors {
		t.Run(name, func(t *testing.T) {
			checked, wire := handleCertificateFixture(t, name)
			require.True(t, handles.IsLaunchHandleSchema(checked.Revealed))
			body, err := handles.CertificateBytes(t.Context(), *checked.Cert)
			require.NoError(t, err)
			require.Equal(t, readFixture(t, "testdata/"+name+".emitted.json"), body)
			require.Equal(t, checked.Revealed, checked.Cert.DecryptedFields)

			var original, emitted map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire, &original))
			require.NoError(t, json.Unmarshal(body, &emitted))
			require.NotContains(t, emitted, "decryptedFields")
			for _, member := range []string{"fields", "keyring"} {
				require.JSONEq(t, string(original[member]), string(emitted[member]))
			}
			var cert certificates.VerifiableCertificate
			require.NoError(t, json.Unmarshal(body, &cert))
			require.NoError(t, cert.Verify(t.Context()))
		})
	}
}

func TestHandleCertificateBytesBadSignature(t *testing.T) {
	checked, _ := handleCertificateFixture(t, "handle-en-us")
	checked.Cert.Fields["handle"] = "AA=="
	body, err := handles.CertificateBytes(t.Context(), *checked.Cert)
	require.ErrorIs(t, err, certificates.ErrInvalidSignature)
	require.Nil(t, body)
}

func TestLaunchHandleSchema(t *testing.T) {
	for _, fields := range []map[string]string{
		{"domain": "", "handle": ""},
		{"domain": "", "handle": "", "userName": ""},
	} {
		require.True(t, handles.IsLaunchHandleSchema(fields))
	}
	for _, fields := range []map[string]string{
		nil,
		{"handle": "", "userName": ""},
		{"domain": "", "handle": "", "Zeta": ""},
		{"domain": "", "handle": "", "userName": "", "Zeta": ""},
	} {
		require.False(t, handles.IsLaunchHandleSchema(fields))
	}
}

type certificatePortability struct {
	Locale       string
	FieldOrders  [][]string
	Certificates map[string]struct {
		SHA256   string
		Verified bool
	}
}

func TestHandleCertificatePortability(t *testing.T) {
	locales := map[string]string{
		"en_US.UTF-8": "en-US",
		"da_DK.UTF-8": "da-DK",
		"sv_SE.UTF-8": "sv-SE",
		"tr_TR.UTF-8": "tr-TR",
	}
	var recorded map[string]certificatePortability
	require.NoError(t, json.Unmarshal(readFixture(t, "testdata/portability.json"), &recorded))
	require.Len(t, recorded, len(locales))
	for env, expected := range locales {
		proof := recorded[env]
		require.Equal(t, expected, proof.Locale)
		require.Equal(t, [][]string{{"domain", "handle"}, {"domain", "handle", "userName"}}, proof.FieldOrders)
		require.Len(t, proof.Certificates, len(certificateVectors))
		for _, name := range certificateVectors {
			hash := sha256.Sum256(readFixture(t, "testdata/"+name+".emitted.json"))
			require.Equal(t, hex.EncodeToString(hash[:]), proof.Certificates[name].SHA256)
			require.True(t, proof.Certificates[name].Verified)
		}
	}

	t.Run("live", func(t *testing.T) {
		sdk := os.Getenv("ANVIL_TS_SDK_DIR")
		if sdk == "" {
			t.Skip("ANVIL_TS_SDK_DIR is unset; skipping live TypeScript SDK verification")
		}
		sdk, err := filepath.Abs(sdk)
		require.NoError(t, err)
		for env := range locales {
			t.Run(env, func(t *testing.T) {
				args := append([]string{"testdata/portability.mjs", sdk}, certificateVectors...)
				cmd := exec.CommandContext(t.Context(), "node", args...)
				cmd.Env = append(cmd.Environ(), "LC_ALL="+env)
				body, err := cmd.Output()
				require.NoError(t, err, "%s", cmd.Stderr)
				var live certificatePortability
				require.NoError(t, json.Unmarshal(body, &live))
				require.Equal(t, recorded[env], live)
			})
		}
	})
}
