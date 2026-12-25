package api

import (
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sdk411QuoteMismatches are the SDK 4.1.1 shapes whose multipart retry differs
// from the quoted request even in the neutral form: the default `{}` JSON body
// is not carried in the form (payment-only), and a typed call with no body
// loses its type in the payment-only form. No node offer advertises multipart
// for these quotes (sdkFormKeepsShape; sdk411_corpus_step2_test.go), and
// /broadcast, POST /data and /relay/q refuse the `{}` body before any offer,
// so no SDK payment can arrive in these forms. (An untyped zero-byte body,
// which the form labels application/octet-stream, agrees once that label
// reads as no type.)
var sdk411QuoteMismatches = map[string]bool{
	"broadcast-default-body": true, "data-default-body": true, "relay-default-body": true, "queue-default-body": true,
	"sidecar-fixed-default-body": true, "sidecar-dynamic-default-body": true, "sidecar-dynamic-delete-default-body": true,
	"sidecar-fixed-typed-no-body": true,
}

// The SDK's signed bytes are a function of the wire request: the corpus
// serializer reproduces every recorded preimage exactly, so a replay that
// signs sdk411Preimage signs what AuthFetch signs.
func TestSDK411CorpusPreimagesMatchWire(t *testing.T) {
	corpus := readSDK411Corpus(t)
	require.Len(t, corpus.Vectors, 122)
	steps := 0
	for _, v := range corpus.Vectors {
		for _, step := range v.Steps {
			require.NotNil(t, step.Preimage, v.ID)
			preimage, err := hex.DecodeString(*step.Preimage)
			require.NoError(t, err)
			got := sdk411Preimage(preimage[:32], step.Method, step.Target, step.Headers, step.body(t))
			require.Equal(t, *step.Preimage, hex.EncodeToString(got), "%s %s", v.ID, v.Transport)
			// SDK 4.1.1 omits the optional message type (BRC-104 §6.2).
			require.NotContains(t, step.AuthHeaders, "x-bsv-auth-message-type", v.ID)
			steps++
		}
	}
	require.Equal(t, 222, steps)
}

// Every vector, both transports: the binding of the paid retry, computed over
// what the handler sees (for multipart, the production unwrap of the recorded
// form), equals the binding of the quoted first request.
func TestSDK411CorpusBindingsMatchQuote(t *testing.T) {
	corpus := readSDK411Corpus(t)
	rows := map[string]bool{}
	for _, row := range paymentBindingTable {
		rows[row.Method+" "+row.Pattern] = true
	}
	transports := map[string]int{}
	for _, v := range corpus.Vectors {
		t.Run(v.ID+"/"+v.Transport, func(t *testing.T) {
			require.True(t, rows[v.Row], "vector row %q is in the binding table", v.Row)
			if len(v.Steps) == 0 {
				// SDK 4.1.1 refuses to send a non-empty body without a type
				// (SimplifiedFetchTransport), before any request.
				require.Equal(t, "broadcast-raw-untyped", v.ID)
				require.Contains(t, v.Outcome, "Content-Type header is required")
				return
			}
			if len(v.Steps) == 1 {
				// Refused by the BRC-31 middleware before any quote: the
				// typed-empty JSON body (the Go verifier adds `{}`, the SDK signs
				// none) and an escaped side-car path. Fenced, as on main.
				require.Equal(t, 401, v.Steps[0].Status)
				require.True(t, strings.Contains(v.ID, "typed-empty") || strings.Contains(v.ID, "escaped"), v.ID)
				return
			}
			require.Len(t, v.Steps, 2)
			quote, retry := v.Steps[0], v.Steps[1]
			require.Equal(t, 402, quote.Status)
			require.Equal(t, 200, retry.Status, "the recorder verified the SDK signature on the paid retry")
			require.NotNil(t, v.Payment)
			require.Equal(t, strings.HasPrefix(v.Transport, "multipart"), retry.multipart())
			transports[v.Transport]++
			if retry.multipart() {
				_, hasHeader := retry.Headers["x-bsv-payment"]
				require.False(t, hasHeader)
				r, ok := sdk411HandlerRequest(t, retry)
				require.True(t, ok)
				require.Equal(t, *v.Payment, r.Header.Get(HeaderBSVPayment))
			} else {
				require.Equal(t, *v.Payment, retry.Headers["x-bsv-payment"])
				require.Equal(t, quote.Headers["content-type"], retry.Headers["content-type"])
			}
			if sdk411QuoteMismatches[v.ID] && retry.multipart() {
				require.NotEqual(t, sdk411Binding(t, quote), sdk411Binding(t, retry))
				return
			}
			require.Equal(t, sdk411Binding(t, quote), sdk411Binding(t, retry))
			quoted, _ := sdk411HandlerRequest(t, quote)
			if row, ok := brc105MultipartRow(quoted); ok && row.innerType == innerTypeNeutral {
				// A side-car is forwarded the type: both transports hand the
				// handler the same literal Content-Type and the same bytes.
				paid, _ := sdk411HandlerRequest(t, retry)
				require.Equal(t, quoted.Header.Get("Content-Type"), paid.Header.Get("Content-Type"))
				require.Equal(t, quote.body(t), readAllBody(t, paid))
			} else if ok && row.innerType == innerTypeAuthenticated {
				// Rule 3 for the handler itself: both transports hand it the
				// same bytes and the same neutral Content-Type. The one literal
				// difference is the SDK's octet-stream label on an untyped
				// part, which none of these routes reads (readBEEF looks only
				// for application/json; POST /data, /relay/q and /q/{id}
				// ignore the type).
				paid, _ := sdk411HandlerRequest(t, retry)
				require.Equal(t, brc105NeutralContentType(quoted.Header.Get("Content-Type")),
					brc105NeutralContentType(paid.Header.Get("Content-Type")))
				if quoted.Header.Get("Content-Type") != "" {
					require.Equal(t, quoted.Header.Get("Content-Type"), paid.Header.Get("Content-Type"))
				}
				require.Equal(t, quote.body(t), readAllBody(t, paid))
			}
		})
	}
	require.Equal(t, map[string]int{"header": 48, "multipart": 49, "multipart-default-limits": 5}, transports)
}

// The vector runs with the SDK's default limits chose multipart on their own:
// each payment exceeds the 8 KiB header budget. One per row kind.
func TestSDK411CorpusDefaultLimitsChooseMultipart(t *testing.T) {
	rows := map[string]bool{}
	for _, v := range readSDK411Corpus(t).Vectors {
		if v.Transport != "multipart-default-limits" {
			continue
		}
		require.Greater(t, len(*v.Payment), 8192)
		require.True(t, v.Steps[1].multipart())
		require.Equal(t, sdk411Binding(t, v.Steps[0]), sdk411Binding(t, v.Steps[1]))
		rows[v.Row] = true
	}
	require.Equal(t, map[string]bool{"POST /broadcast": true, "POST /relay/q": true, "POST /q/{id}": true,
		"* /svc/{name}/... fixed price": true, "* /svc/{name}/... pricing=sidecar": true}, rows)
}

func readAllBody(t *testing.T, r *http.Request) []byte {
	t.Helper()
	if r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	if len(body) == 0 {
		return nil
	}
	return body
}
