package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

func assertBRC121FixedRefusal(t *testing.T, w *httptest.ResponseRecorder, code, description string) {
	t.Helper()
	message := "BRC-121 payment refused: " + description
	want, err := json.Marshal(codedError{Status: "error", Code: code, Description: message, Error: message})
	if err != nil {
		t.Fatal(err)
	}
	if w.Body.String() != string(want)+"\n" {
		t.Errorf("body = %s, want %s", w.Body.String(), want)
	}
}

func TestLogLeakBRC121RefusalLogCodes(t *testing.T) {
	for _, tc := range []struct {
		code string
		err  error
	}{
		{codeBRC121Busy, errBRC121ClientBusy},
		{codeBRC121Replayed, fmt.Errorf("%w: private payment detail", brc121ReplayRefusal())},
	} {
		var logs bytes.Buffer
		gate := &brc121Gate{logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
		gate.writeBRC121Refusal(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/paid", nil), 0, tc.err)
		if got := logs.String(); !strings.Contains(got, "code="+tc.code) || strings.Contains(got, "private payment detail") {
			t.Errorf("refusal %s lost its code or exposed detail in %s", tc.code, got)
		}
	}
}

func TestLogLeakBRC121ValidationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, code, description string
		edit                    func(*brc121Fix, map[string]string)
	}{
		{"missing output", codeBRC121Underpaid, "the payment output is missing or underpaid", func(_ *brc121Fix, h map[string]string) {
			h[headerBRC121Vout] = "42"
		}},
		{"trailing bytes", codeBRC121BadBEEF, "x-bsv-beef must contain a supported Atomic BEEF", func(_ *brc121Fix, h map[string]string) {
			raw, _ := base64.StdEncoding.DecodeString(h[headerBRC121Beef])
			h[headerBRC121Beef] = base64.StdEncoding.EncodeToString(append(raw, 1, 2, 3, 4))
		}},
		{"stale time", codeBRC121Stale, "x-bsv-time is outside the payment freshness window", func(f *brc121Fix, h map[string]string) {
			h[headerBRC121Time] = strconv.FormatInt(f.now.Add(-48*time.Second).UnixMilli(), 10)
		}},
		{"malformed header", codeBRC121Malformed, "payment headers are missing or malformed", func(_ *brc121Fix, h map[string]string) {
			h[headerBRC121Nonce] = "invalid"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBRC121Fix(t, 100)
			h := f.payment(t, 100, brc121Pay{})
			tc.edit(f, h)
			w := f.serve(brc121Path, "192.0.2.1:1", h)
			if w.Code != http.StatusPaymentRequired || w.Header().Get(headerBRC121Sats) != "100" ||
				w.Header().Get(headerBRC121Server) != f.server().ToDERHex() || w.Header().Get("Retry-After") != "" {
				t.Fatalf("refusal = %d %v", w.Code, w.Header())
			}
			assertBRC121FixedRefusal(t, w, tc.code, tc.description)
		})
	}
}

func TestLogLeakBRC121SweepDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		wantKept            int
		edit                func(t *testing.T, f *brc121Fix, txid string)
	}{
		{"read failed", "sweep_journal_read_failed", "journal read failed", 1, func(t *testing.T, f *brc121Fix, txid string) {
			key := append(append([]byte{}, brc121EntryPrefix...), txid...)
			if err := f.pg.brc121.journal.db.Put(key, []byte("private sweep detail"), brc121Sync); err != nil {
				t.Fatal(err)
			}
		}},
		{"expired", "sweep_expired", "journal entry expired unclaimed", 0, func(_ *testing.T, f *brc121Fix, _ string) {
			f.now = f.now.Add(brc121JournalTTL)
		}},
		{"unreadable", "sweep_entry_unreadable", "journal entry unreadable, dropped", 0, func(t *testing.T, f *brc121Fix, txid string) {
			j := f.pg.brc121.journal
			e, ok, err := j.lookup(txid)
			if err != nil || !ok {
				t.Fatalf("read kept payment: found=%t, err=%v", ok, err)
			}
			e.BEEF = []byte("private sweep detail")
			data, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			key := append(append([]byte{}, brc121EntryPrefix...), txid...)
			if err := j.db.Put(key, data, brc121Sync); err != nil {
				t.Fatal(err)
			}
		}},
		{"network refused", "sweep_network_refused", "kept payment refused by the network", 0, func(_ *testing.T, f *brc121Fix, _ string) {
			f.arc.answer("REJECTED", 0)
		}},
		{"record failed", "sweep_record_failed", "kept payment not yet recorded", 1, func(_ *testing.T, f *brc121Fix, _ string) {
			f.wallet.internalizeErr = errors.New("private sweep detail")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBRC121Fix(t, 100)
			var logs bytes.Buffer
			f.pg.brc121.logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.pg.brc121.beforeRecord = func() error { return errors.New("keep for sweep") }
			h := f.payment(t, 100, brc121Pay{})
			w := f.serve(brc121Path, "192.0.2.1:1", h)
			if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeBRC121PaymentKept || f.journaled() != 1 {
				t.Fatalf("payment was not kept: %d %s", w.Code, w.Body.String())
			}
			p := &brc121Payment{}
			if err := p.decodeBRC121BEEF(h[headerBRC121Beef]); err != nil {
				t.Fatal(err)
			}
			txid := p.txid.String()
			logs.Reset()
			f.now = f.now.Add(2 * time.Minute)
			tc.edit(t, f, txid)
			f.pg.sweepBRC121(context.Background())
			if got := logs.String(); !strings.Contains(got, tc.message) ||
				!strings.Contains(got, "code="+tc.code) || strings.Contains(got, txid) ||
				strings.Contains(got, "error=") || strings.Contains(got, "private sweep detail") {
				t.Errorf("unexpected sweep diagnostic: %s", got)
			}
			if tc.code != "sweep_expired" && !strings.Contains(logs.String(), "error_class=") {
				t.Errorf("missing error class in %s", logs.String())
			}
			if got := f.journaled(); got != tc.wantKept {
				t.Fatalf("kept payments = %d, want %d", got, tc.wantKept)
			}
		})
	}
}

func TestLogLeakBRC121SetupDiagnostic(t *testing.T) {
	var logs bytes.Buffer
	pg := newServerPaymentGate(withEarnings(t, ServerConfig{
		PaymentSatoshis: 100,
		PayeeScriptHex:  testPayeeScript(t),
		Wallet:          struct{ sdk.Interface }{},
		Logger:          slog.New(slog.NewTextHandler(&logs, nil)),
	}), nil)
	if pg == nil || pg.brc121 != nil {
		t.Fatal("expected the payment gate with BRC-121 disabled")
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, "BRC-121 payments are off") {
			continue
		}
		if !strings.Contains(line, "error_class=other") || strings.Contains(line, "error=") {
			t.Errorf("unexpected setup diagnostic: %s", line)
		}
		return
	}
	t.Errorf("missing BRC-121 setup diagnostic in %s", logs.String())
}
