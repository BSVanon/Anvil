package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakDecodedResponseFields(t *testing.T) {
	s := testlog.For("response fields")
	s.Path = "trace/item"
	body := fmt.Sprintf(`{"txid":%q,"nested":{"txid":%q},"trace\/item":"value","debug":"trace\/item","duplicate":"trace\/item","duplicate":""}`, s.TxID, s.TxID)
	require.ElementsMatch(t, []testlog.Finding{
		{Surface: "body", Kind: "txid"},
		{Surface: "body", Kind: "path"},
		{Surface: "body", Kind: "path"},
		{Surface: "body", Kind: "path"},
	}, successLeaks(s, []byte(body), []string{"txid"}))

	array := `{"rows":[{"txid":"` + s.TxID + `"}],"other":[{"txid":"` + s.TxID + `"}]}`
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "txid"}},
		successLeaks(s, []byte(array), []string{"rows.*.txid"}))
	object := `{"rows":{"*":{"txid":"` + s.TxID + `"}}}`
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "txid"}},
		successLeaks(s, []byte(object), []string{"rows.*.txid"}))
	duplicateAllowed := fmt.Sprintf(`{"txid":%q,"txid":%q}`, s.TxID, s.TxID)
	require.Equal(t, []testlog.Finding{{Surface: "body", Kind: "txid"}, {Surface: "body", Kind: "txid"}},
		successLeaks(s, []byte(duplicateAllowed), []string{"txid"}))
}

func TestLogLeakMalformedJSONResponse(t *testing.T) {
	if os.Getenv("TESTLOG_MALFORMED_RESPONSE") == "1" {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
		_, _ = w.WriteString(`{"error":`)
		logLeakResponse(t, w.Result())
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLogLeakMalformedJSONResponse$")
	cmd.Env = append(os.Environ(), "TESTLOG_MALFORMED_RESPONSE=1")
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "%s", out)
	require.Contains(t, string(out), "response declares application/problem+json but contains invalid JSON")
}

func TestLogLeakTypedBEEFResponse(t *testing.T) {
	if mutation := os.Getenv("TESTLOG_BEEF_RESPONSE"); mutation != "" {
		server := testServer(t)
		defer server.Close()
		s := testlog.For("typed BEEF response")
		tc, _ := logLeakTxBEEFPath(t, server, &s, "success")
		w := logLeakDirect(t, server.Handler(), http.MethodGet, tc.target, "", s)
		require.Equal(t, http.StatusOK, w.Code)
		if mutation == "valid" {
			tc.check(t, w)
			return
		}
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		switch mutation {
		case "substituted":
			body["beef"] = hex.EncodeToString([]byte("unrelated proof"))
		case "unknown":
			body["extra"] = "unlisted reply field"
		}
		w.Body.Reset()
		require.NoError(t, json.NewEncoder(w.Body).Encode(body))
		tc.check(t, w)
		return
	}
	for _, row := range []struct{ mutation, problem string }{
		{"substituted", "BEEF response differs from the fixture bytes"},
		{"unknown", `unknown field "extra"`},
	} {
		t.Run(row.mutation, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestLogLeakTypedBEEFResponse$")
			cmd.Env = append(os.Environ(), "TESTLOG_BEEF_RESPONSE="+row.mutation)
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "%s", out)
			require.Contains(t, string(out), row.problem)
		})
	}
	t.Run("valid", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLogLeakTypedBEEFResponse$")
		cmd.Env = append(os.Environ(), "TESTLOG_BEEF_RESPONSE=valid")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	})
}

func TestLogLeakEngineChildOutpointSurfaces(t *testing.T) {
	s := testlog.For("primary outpoint")
	child := testlog.For("child outpoint")
	outpoint := child.TxID + "_0"
	t.Run("Anvil log", func(t *testing.T) {
		capture := testlog.Start(t)
		slog.Error("unknown lookup service", "outpoint", outpoint)
		require.Equal(t, []testlog.Finding{{Surface: "log", Kind: "underscore outpoint"}},
			child.Find("log", capture.Finish().Log))
	})
	t.Run("external log positive control", func(t *testing.T) {
		capture := testlog.Start(t)
		capture.PlantUnscrubbedDependencyRecord(slog.String("outpoint", outpoint))
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		_, err := fmt.Fprint(w, `{}`)
		require.NoError(t, err)
		require.Equal(t, []testlog.Finding{{Surface: "log", Kind: "child underscore outpoint"}},
			logLeakEngineFindings(t, s, capture, w, child.TxID+".0"))
	})

	capture := testlog.Start(t)
	upper := strings.ToUpper(child.TxID)
	slog.Error("lookup failure", "outpoint", upper+":0")
	testlog.DependencyRecord(slog.Default(), slog.String("outpoint", outpoint))
	_, err := fmt.Fprint(os.Stdout, child.TxID+".0")
	require.NoError(t, err)
	_, err = fmt.Fprint(os.Stderr, child.TxID+":0")
	require.NoError(t, err)
	w := httptest.NewRecorder()
	w.Header().Set("X-Outpoint", upper+"_0")
	_, err = fmt.Fprintf(w, `{"outpoint":%q}`, upper+".0")
	require.NoError(t, err)
	// Exact matching requires the dependency outpoint to be scrubbed and
	// the other planted values to be detected on their original surfaces.
	require.ElementsMatch(t, []testlog.Finding{
		{Surface: "log (Anvil reply)", Kind: "child colon outpoint"},
		{Surface: "stdout", Kind: "child dot outpoint"},
		{Surface: "stderr", Kind: "child colon outpoint"},
		{Surface: "header X-Outpoint", Kind: "child underscore outpoint"},
		{Surface: "body", Kind: "child dot outpoint"},
	}, logLeakEngineFindings(t, s, capture, w, child.TxID+".0"))
}
