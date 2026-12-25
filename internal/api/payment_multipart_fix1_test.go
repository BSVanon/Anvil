package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/stretchr/testify/require"
)

// Fix 1 item 1: a chunked multipart paid retry on /broadcast is admissible.
// Fix 3 item 1: its form reads under the SDK's 7 MiB form limit with the
// parse weight, declared or chunked, which fits the guard pool (8 x 7 MiB +
// 32 MiB), where /broadcast's own 32 MiB cap with the parse weight did not
// (288 MiB > 284 MiB). The handler runs holding that weight.
func TestChunkedMultipartBroadcastIsAdmitted(t *testing.T) {
	const boundary = "----BsvPaymentabc"
	form := "--" + boundary + "\r\n" + brc105PaymentPart + "small"
	guard := routeguard.New(defaultGuardPool, 1, 1, 20*time.Millisecond)
	srv := &Server{brc31BodyGuard: guard}
	held := int64(-1)
	handler := srv.boundBRC31Body(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held = guard.Reserved()
		w.WriteHeader(http.StatusNoContent)
	}))
	parse := func(n int) int64 {
		weight, _ := broadcastFormRoute().Reservation(int64(n))
		return weight
	}
	plain := func(n int) int64 { return brc31BodyExpansion * int64(n) }
	for _, tc := range []struct {
		name, path, contentType, body string
		chunked                       bool
		want                          int64
	}{
		{"broadcast chunked multipart", "/broadcast", "multipart/form-data; boundary=" + boundary, form, true, parse(len(form))},
		{"broadcast declared multipart", "/broadcast", "multipart/form-data; boundary=" + boundary, form, false, parse(len(form))},
		{"broadcast chunked raw", "/broadcast", "application/octet-stream", "rawbeef", true, plain(len("rawbeef"))},
		{"data chunked multipart", "/data", "multipart/form-data; boundary=" + boundary, form, true, parse(len(form))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Pattern = "POST " + tc.path
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("X-BSV-Auth-Version", "0.1")
			if tc.chunked {
				req.ContentLength = -1
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
			require.Equal(t, tc.want, held, "the reservation the handler runs under")
			require.Zero(t, guard.Reserved())
		})
	}
	route := brc31TxRoute(false).route
	plainMax, _ := route.Reservation(route.MaxBody)
	require.LessOrEqual(t, plainMax, int64(defaultGuardPool), "the /broadcast cap fits the guard pool")
	formMax, _ := broadcastFormRoute().Reservation(maxBRC105MultipartBodyBytes)
	require.LessOrEqual(t, formMax, int64(defaultGuardPool), "the /broadcast form limit fits the guard pool")
}

// Fix 1 item 2: an untyped body (no Content-Type on the header transport, the
// SDK's application/octet-stream label in the form) and a typed octet-stream
// body each recover across transports, in both directions. A header record
// keeps base's form; a multipart record names the neutral type.
func TestUntypedBodyRecoversAcrossTransports(t *testing.T) {
	body := []byte{0x01, 0x02, 0x03}
	const payment = `{"derivationPrefix":"p","derivationSuffix":"s","transaction":"AA=="}`
	for _, path := range []string{"/broadcast", "/data"} {
		for _, headerType := range []string{"", "application/octet-stream"} {
			header := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			header.Header.Set(HeaderBSVPayment, payment)
			if headerType != "" {
				header.Header.Set("Content-Type", headerType)
			}
			header = withBRC105BodyHash(header, body)

			const boundary = "----BsvPaymentabc"
			wire := "--" + boundary + "\r\n" + brc105PaymentHeaders + payment + "\r\n--" + boundary + brc105BodyHeaders +
				"application/octet-stream\r\n\r\n" + string(body) + "\r\n--" + boundary + "--\r\n"
			form := httptest.NewRequest(http.MethodPost, path, strings.NewReader(wire))
			form.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
			form = form.WithContext(context.WithValue(form.Context(), brc105MultipartKey{},
				brc105MultipartRequest{boundary: boundary, wire: []byte(wire), maxBody: 1 << 20}))
			var multipart *http.Request
			(&Server{}).unwrapBRC105Multipart(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { multipart = r })).
				ServeHTTP(httptest.NewRecorder(), form)
			require.NotNil(t, multipart)
			require.Equal(t, "application/octet-stream", multipart.Header.Get("Content-Type"), "the handler sees the part's label")

			headerRecord := brc105RecoveryRecord{Request: brc105RecoveryBinding(header)}
			multipartRecord := brc105RecoveryRecord{Request: brc105RecoveryBinding(multipart)}
			require.Equal(t, brc105RecoveryBindingForType(header, headerType), headerRecord.Request, "header records keep base's form")
			require.True(t, strings.HasPrefix(multipartRecord.Request, brc105MultipartRecoveryVersion))
			require.True(t, headerRecord.matchesRequest(multipart), "%s %q: header record, multipart retry", path, headerType)
			require.True(t, multipartRecord.matchesRequest(header), "%s %q: multipart record, header retry", path, headerType)
			require.True(t, headerRecord.matchesRequest(header))
			require.True(t, multipartRecord.matchesRequest(multipart))

			// A different body never matches.
			other := withBRC105BodyHash(header.Clone(header.Context()), []byte("other"))
			require.False(t, multipartRecord.matchesRequest(other))
			require.False(t, headerRecord.matchesRequest(other))
		}
	}
}
