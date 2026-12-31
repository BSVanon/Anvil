package api

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type logLeakHeaderProfile uint8

const (
	noRefusalHeaders logLeakHeaderProfile = iota
	brc31Headers
	nosniffHeaders
	brc31NosniffHeaders
	corsHeaders
	privateCORSHeaders
	queueHeaders
	originExposeHeaders
	cdnHeaders
	feedHeaders
	corsNosniffHeaders
	contentDirectoryHeaders
	uploadHeaders
)

func logLeakCORSHeaders(methods, allowed, exposed string) http.Header {
	return http.Header{
		"Access-Control-Allow-Origin":   {"*"},
		"Access-Control-Allow-Methods":  {methods},
		"Access-Control-Allow-Headers":  {allowed},
		"Access-Control-Expose-Headers": {exposed},
	}
}

func (p logLeakHeaderProfile) header(inner bool) http.Header {
	h := make(http.Header)
	switch p {
	case brc31Headers, brc31NosniffHeaders:
		h = logLeakCORSHeaders("GET, POST, PUT, PATCH, DELETE, OPTIONS", corsPaidAllowedHeaders, corsPaidExposedHeaders)
	case corsHeaders, corsNosniffHeaders, privateCORSHeaders, contentDirectoryHeaders:
		h = logLeakCORSHeaders(corsDefaultMethods, corsAllowedHeaders, corsExposedHeaders)
	case originExposeHeaders:
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Expose-Headers", corsExposedHeaders)
	case queueHeaders:
		h = logLeakCORSHeaders("POST, OPTIONS", corsPaidAllowedHeaders+", "+queueSecretHeader+", "+queueSignatureHeader+", "+queueTimeHeader+", "+queueQuoteHeader+", "+queueQuoteAuthHeader, corsPaidExposedHeaders)
	case cdnHeaders:
		h = logLeakCORSHeaders("GET, HEAD, OPTIONS", "Range, If-Range, If-None-Match, If-Modified-Since, Content-Type", "Accept-Ranges, Content-Range, Content-Length, Content-Type, ETag, Last-Modified, Retry-After")
	case feedHeaders:
		h = logLeakCORSHeaders("GET, OPTIONS", "Content-Type, Accept, X-Anvil-Capability, Last-Event-ID", "Retry-After")
	case uploadHeaders:
		h = logLeakCORSHeaders("PUT, OPTIONS", "Content-Type, Content-Length", "Retry-After")
	}
	switch p {
	case nosniffHeaders, brc31NosniffHeaders, corsNosniffHeaders, contentDirectoryHeaders:
		h.Set("X-Content-Type-Options", "nosniff")
	}
	switch p {
	case queueHeaders, feedHeaders, contentDirectoryHeaders:
		h.Set("Cache-Control", "no-store")
	case privateCORSHeaders:
		h.Set("Cache-Control", "private, no-store")
		h["Vary"] = []string{"Authorization", "X-Anvil-Auth"}
		if inner {
			h.Set("Vary", "Authorization, X-Anvil-Auth")
		}
	}
	return h
}

func (c logLeakResponseContract) withHeaders(h http.Header, dynamic ...string) logLeakResponseContract {
	c.headers, c.dynamicHeaders = h, dynamic
	return c
}

func logLeakRequireRefusalHeaders(t *testing.T, want, actual http.Header, dynamic []string, wireBody string) {
	t.Helper()
	for _, name := range dynamic {
		values := actual.Values(name)
		require.Len(t, values, 1, name)
		require.NotEmpty(t, values[0], name)
		switch name {
		case "Date":
			_, err := http.ParseTime(values[0])
			require.NoError(t, err)
		case "Content-Length":
			require.Equal(t, strconv.Itoa(len(wireBody)), values[0])
		}
		want[name] = values
	}
	require.Equal(t, want, actual, "exact refusal header set")
}

// AuthFetch verifies the signed values before the refusal shape is checked.
var logLeakAuthResponseHeaders = []string{
	"X-Bsv-Auth-Identity-Key", "X-Bsv-Auth-Message-Type", "X-Bsv-Auth-Nonce",
	"X-Bsv-Auth-Request-Id", "X-Bsv-Auth-Signature", "X-Bsv-Auth-Version", "X-Bsv-Auth-Your-Nonce",
}

func (c *logLeakBoxCall) refuse(answer queueAnswer, contract logLeakResponseContract, headers http.Header) {
	c.t.Helper()
	c.checkPrivacy(answer, c.s.Find("body", string(answer.body)))
	profile := brc31Headers
	dynamic := logLeakAuthResponseHeaders
	switch {
	case c.requestPath == "/relay/q":
		dynamic = append(append([]string(nil), dynamic...), "X402-Receipt")
	case strings.HasPrefix(c.requestPath, "/q/"), strings.HasPrefix(c.requestPath, "/pool/"):
		profile, dynamic = queueHeaders, nil
	case strings.HasPrefix(c.requestPath, "/f/"):
		profile, dynamic = feedHeaders, nil
	}
	expected := profile.header(c.inner)
	for name, values := range headers {
		expected[name] = values
	}
	contract.withHeaders(expected, dynamic...).check(c.t, answer.code, answer.header, string(answer.body), c.s)
}

func logLeakPathRefusalHeaderContract(pattern, variant string, inner bool) logLeakResponseContract {
	contract := logLeakResponseContract{contentType: "application/json", headers: corsHeaders.header(inner)}
	switch pattern {
	case "GET /tx/{txid}/beef":
		contract.headers = privateCORSHeaders.header(inner)
	case "GET /content/{origin}":
		contract.contentType, contract.headers = "text/plain; charset=utf-8", corsNosniffHeaders.header(inner)
	case "GET /content/{origin}/{path...}":
		contract.contentType, contract.headers = "text/plain; charset=utf-8", contentDirectoryHeaders.header(inner)
	case "GET /admin/sites/{entry}/scope":
		contract.headers = brc31Headers.header(inner)
	case "POST /bootstrap/block/{blockHash}":
		contract.contentType = "text/plain; charset=utf-8"
		contract.headers = http.Header{"Access-Control-Allow-Origin": {"*"}, "X-Content-Type-Options": {"nosniff"}}
	case "GET /chaintracks/v2/header/height/{height}":
		if variant != "bad height" {
			contract.headers.Set("Cache-Control", "no-cache")
		}
	case "GET /tx/{txid}/{vout}/spent":
		if variant == "rate" {
			contract.headers.Set("Retry-After", "60")
		}
	}
	return contract
}
