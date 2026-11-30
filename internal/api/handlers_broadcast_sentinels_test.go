package api

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestBroadcastPreservesBEEFPublicSentinels(t *testing.T) {
	valid := buildValidBEEF(t)
	noSubject := append([]byte(nil), valid...)
	for i := 4; i < 36; i++ {
		noSubject[i] = 0
	}
	nested := make([]byte, 36)
	binary.LittleEndian.PutUint32(nested, transaction.ATOMIC_BEEF)
	nested = append(nested, valid...)

	for name, test := range map[string]struct {
		beef    []byte
		message string
	}{
		"no subject":    {noSubject, "parse transaction from BEEF: BEEF carries no subject transaction"},
		"short atomic":  {valid[:20], "parse BEEF: atomic BEEF is too short"},
		"nested atomic": {nested, "parse BEEF: an atomic BEEF wraps another atomic BEEF"},
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			testServerGullible(t).handleBroadcast(w, httptest.NewRequest(http.MethodPost, "/broadcast", bytes.NewReader(test.beef)))
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("broadcast = %d %s", w.Code, w.Body.String())
			}
			var response BroadcastResponse
			if err := json.NewDecoder(w.Body).Decode(&response); err != nil {
				t.Fatal(err)
			}
			if response.Message != test.message {
				t.Fatalf("message = %q, want %q", response.Message, test.message)
			}
		})
	}
}
