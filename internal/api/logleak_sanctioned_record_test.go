package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/testlog"
)

type logLeakSanctionedRecord struct {
	level               slog.Level
	message, key, value string
}

func (record logLeakSanctionedRecord) checkRequest(r *http.Request, request []logLeakRequestValue) error {
	txid := testlog.Sentinels{TxID: record.value}
	if record.value == "" {
		return fmt.Errorf("sanctioned record has an empty value")
	}
	for _, field := range request {
		root, _, _ := strings.Cut(strings.ToLower(field.name), ".")
		// These carriers can supply a transaction whose txid is implicit in
		// the bytes. Refuse a declaration even when the ID is absent as text.
		if field.surface == "binary body" ||
			strings.EqualFold(field.name, HeaderBSVPayment) ||
			(field.surface == "body" && (root == "tx" || root == "inputbeef")) ||
			(field.surface == "header" && field.name == "content-type" && strings.HasPrefix(strings.ToLower(field.value), "multipart/")) ||
			len(txid.Find("request", field.value)) > 0 {
			return fmt.Errorf("sanctioned record may contain a request-derived value on %s", field.surface)
		}
	}
	// An internalization can carry the client's transaction in its body.
	if r.URL.Path == "/wallet/internalize" {
		return fmt.Errorf("internalized transactions cannot be sanctioned")
	}
	return nil
}

func (record logLeakSanctionedRecord) find(out testlog.Output, headers http.Header, body []byte, values map[string]string) []testlog.Finding {
	if record.value == "" {
		return nil
	}
	txid := testlog.Sentinels{TxID: record.value}
	// The capture uses slog's text handler. Mask the value in the first
	// matching record and leave any other attributes in the scan.
	want := fmt.Sprintf("level=%s msg=%s %s=%s", record.level, strconv.Quote(record.message), record.key, record.value)
	offset := 0
	for line := range strings.SplitSeq(out.Log, "\n") {
		stamp, fields, _ := strings.Cut(line, " ")
		if rest, match := strings.CutPrefix(fields, want); match && (rest == "" || strings.HasPrefix(rest, " ")) {
			if _, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(stamp, "time=")); strings.HasPrefix(stamp, "time=") && err == nil {
				end := offset + len(stamp) + 1 + len(want)
				out.Log = out.Log[:end-len(record.value)] + out.Log[end:]
				break
			}
		}
		offset += len(line) + 1
	}
	found := append(txid.InOutput(out), txid.InHeaders(headers)...)
	return append(found, logLeakBodyWithValues(txid, body, values)...)
}
