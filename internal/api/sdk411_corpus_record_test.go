package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

const sdk411CorpusFile = "testdata/sdk411_corpus/corpus.json"

// sdk411QueueID is the queue ID the corpus queue vectors name; a replay maps
// it to its own paid queue (the ID is part of the path, never of a binding
// rule).
const sdk411QueueID = "5d411c0a5d411c0a5d411c0a5d411c0a"

// sdk411RenewData is the object the corpus renew vector names, so a replay can
// store it first.
var sdk411RenewData = []byte("sdk411 corpus renew object")

// TestRecordSDK411Corpus regenerates the corpus. It runs only when
// ANVIL_SDK411_DIR names an installed @bsv/sdk 4.1.1 package directory:
//
//	ANVIL_SDK411_DIR=$TMPDIR/s7sdk/node_modules/@bsv/sdk go test ./internal/api -run TestRecordSDK411Corpus -count=1
//
// The recorder is the vendored BRC-31 middleware in front of a handler that
// answers an unpaid request with a BRC-105 offer advertising both transports,
// and a paid one with 200. Every recorded step that reached the handler was
// verified by the middleware against the SDK's own signature.
func TestRecordSDK411Corpus(t *testing.T) {
	sdkDir := os.Getenv("ANVIL_SDK411_DIR")
	if sdkDir == "" {
		t.Skip("set ANVIL_SDK411_DIR to an @bsv/sdk 4.1.1 package directory to record the corpus")
	}
	node := os.Getenv("NODE")
	if node == "" {
		node = "node"
	}
	_, _, serverWallet := newKeyWallet(t)
	authMW := middleware.NewAuth(serverWallet, middleware.WithAuthSessionManager(auth.NewSessionManager()))
	recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context()); err != nil || identity == nil {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		// A paid retry carries the payment header or a form whose first part
		// is the payment; a call whose own body is a form is not paid by it.
		body, _ := io.ReadAll(r.Body)
		boundary := brc105BoundaryPattern.FindStringSubmatch(r.Header.Get("Content-Type"))
		paidForm := boundary != nil && bytes.HasPrefix(body, []byte("--"+boundary[1]+boundary[2]+"\r\n"+brc105PaymentPart))
		if r.Header.Get(HeaderBSVPayment) == "" && !paidForm {
			prefix := make([]byte, 16)
			_, _ = rand.Read(prefix)
			w.Header().Set(headerBRC105Version, "1.0")
			w.Header().Set(headerBRC105Sats, "10")
			w.Header().Set(headerBRC105Prefix, base64.StdEncoding.EncodeToString(prefix))
			w.Header().Set(headerBRC105Transports, "header, multipart")
			writeCodedError(w, http.StatusPaymentRequired, codePaymentRequired, "Payment required.")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"recorded": true})
	})
	server := httptest.NewServer(authMW.HTTPHandler(recorder))
	t.Cleanup(server.Close)

	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	env := &envelope.Envelope{Type: "data", Topic: "sdk411:corpus", Payload: `{"corpus":true}`, Durable: true, Timestamp: 1766448000}
	env.Sign(key)
	envelopeJSON, err := env.Marshal()
	require.NoError(t, err)
	relayJSON, err := json.Marshal(relayRequest{To: relayTestDestination, ContentType: "text/plain", Body: base64.StdEncoding.EncodeToString([]byte("corpus relay"))})
	require.NoError(t, err)
	inputs, err := json.Marshal(map[string]string{
		"beefHex": hex.EncodeToString(buildValidBEEF(t)), "envelope": string(envelopeJSON), "uhrpUrl": storageTestURL(t, sdk411RenewData),
		"relay": string(relayJSON), "queueID": sdk411QueueID,
		// A placeholder toll script: the replay builds its own payment to its
		// own queue's toll.
		"tollScriptHex": "76a914" + strings.Repeat("00", 20) + "88ac",
	})
	require.NoError(t, err)
	scratch := t.TempDir()
	inputsFile := filepath.Join(scratch, "inputs.json")
	require.NoError(t, os.WriteFile(inputsFile, inputs, 0o600))
	out, err := filepath.Abs(sdk411CorpusFile)
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), node, "testdata/sdk411_corpus/capture.mjs", server.URL, inputsFile, out, sdkDir)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	t.Log(string(output))
}
