package api

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/errclass"
)

var errTestPaymentFixedReason = errclass.Fixed("fixed payment diagnostic")

func TestDirectPaymentRejectionLog(t *testing.T) {
	const private = "private-payment-detail"
	tests := []struct {
		name   string
		err    error
		status int
		fields string
	}{
		{"busy", errDirectPaymentSubmitsBusy, http.StatusServiceUnavailable, " code=ERR_DIRECT_PAYMENT_BUSY"},
		{"replay_full", errPaymentReplayFull, http.StatusServiceUnavailable, " code=ERR_PAYMENT_REPLAY_FULL"},
		{"no_arc", errDirectPaymentUnavailable, http.StatusPaymentRequired, " code=ERR_DIRECT_PAYMENT_UNAVAILABLE"},
		{"malformed", errPaymentMalformed("invalid payment", errors.New(private)), http.StatusPaymentRequired, " code=ERR_PAYMENT_MALFORMED"},
		{"unknown_code", &paymentRefusal{code: private, msg: "payment refused"}, http.StatusPaymentRequired, " code=payment_refused"},
		{"fixed_reason", fmt.Errorf("%s: %w", private, errTestPaymentFixedReason), http.StatusPaymentRequired, ` reason="fixed payment diagnostic"`},
		{"private_error", errors.New(private), http.StatusPaymentRequired, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			pg := &PaymentGate{logger: logger}
			w := httptest.NewRecorder()
			pg.writePaymentRejection(w, httptest.NewRequest(http.MethodGet, "/stats", nil), tc.err)
			if w.Code != tc.status {
				t.Fatalf("HTTP status = %d, want %d", w.Code, tc.status)
			}
			want := fmt.Sprintf("level=DEBUG msg=\"direct payment rejected\" status=%d error_class=other%s\n", w.Code, tc.fields)
			if logged := logs.String(); !strings.HasSuffix(logged, want) || strings.Contains(logged, private) {
				t.Fatalf("log = %q, want %q", logged, want)
			}
		})
	}
}

func TestBRC105BootLogInvalidPrefixHeader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, brc105PrefixFile)
	const invalidHeader = "private-invalid-prefix-header"
	if err := os.WriteFile(path, []byte(invalidHeader+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats:      1,
		PayeeScriptHex: testPayeeScript(t),
		Wallet:         brc105AcceptingNode(t),
		DataDir:        dir,
		Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if gate == nil {
		t.Fatal("payment gate was not created")
	}
	defer gate.close()
	if gate.brc105 != nil {
		t.Fatal("BRC-105 started with an invalid journal header")
	}
	const warning = `level=WARN msg="BRC-105 payments are off" error_class=other reason="BRC-105 prefix store has an invalid header"`
	if logged := logs.String(); !strings.HasSuffix(logged, warning+"\n") ||
		strings.Contains(logged, dir) || strings.Contains(logged, brc105PrefixFile) || strings.Contains(logged, invalidHeader) {
		t.Fatalf("log = %q, want %q with the journal path and contents omitted", logged, warning)
	}
}

func TestBRC105BootLogOmitsEmptyReason(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, brc105PrefixFile)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats:      1,
		PayeeScriptHex: testPayeeScript(t),
		Wallet:         brc105AcceptingNode(t),
		DataDir:        dir,
		Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if gate == nil {
		t.Fatal("payment gate was not created")
	}
	defer gate.close()
	if gate.brc105 != nil {
		t.Fatal("BRC-105 started with a directory in place of the prefix journal")
	}
	const warning = `level=WARN msg="BRC-105 payments are off" error_class=other`
	if logged := logs.String(); !strings.HasSuffix(logged, warning+"\n") ||
		strings.Contains(logged, dir) || strings.Contains(logged, brc105PrefixFile) {
		t.Fatalf("log = %q, want %q with no reason or path", logged, warning)
	}
}
