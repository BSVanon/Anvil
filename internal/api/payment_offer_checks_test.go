package api

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefscan"
	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func sdk411StepOf(method, target, contentType string, body []byte) sdk411Step {
	step := sdk411Step{Method: method, Target: target, Headers: map[string]string{}}
	if contentType != "" {
		step.Headers["content-type"] = contentType
	}
	if body != nil {
		encoded := base64.StdEncoding.EncodeToString(body)
		step.Body = &encoded
	}
	return step
}

// sdk411PaidStep is step paid with payment on transport: the payment header,
// or the SDK's multipart form with the body part typed as step was.
func sdk411PaidStep(step sdk411Step, transport, payment string) sdk411Step {
	paid := sdk411StepOf(step.Method, step.Target, step.Headers["content-type"], nil)
	paid.Body = step.Body
	if transport == "header" {
		paid.Headers["x-bsv-payment"] = payment
		return paid
	}
	boundary := "----BsvPayment" + strings.Repeat("ab", 16)
	innerType := step.Headers["content-type"]
	var inner []byte
	if step.Body != nil {
		inner, _ = base64.StdEncoding.DecodeString(*step.Body)
		if innerType == "" {
			innerType = "application/octet-stream"
		}
	}
	form := []byte(multipartPaymentWire(boundary, payment, innerType, string(inner)))
	encoded := base64.StdEncoding.EncodeToString(form)
	paid.Body = &encoded
	paid.Headers["content-type"] = "multipart/form-data; boundary=" + boundary
	return paid
}

func signedTestEnvelope(t *testing.T, env *envelope.Envelope) []byte {
	t.Helper()
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	env.Sign(key)
	raw, err := env.Marshal()
	require.NoError(t, err)
	return raw
}

// Fix 1 item 3: the deterministic refusals of /broadcast and POST /data run on
// the first, unpaid request, before any 402, with the handler's own answers.
// No offer and no settlement follow. A paid retry of the same shape (a payment
// quoted for a servable request) still meets the paid handler's own check, on
// either transport, as before.
func TestDeterministicRefusalsComeBeforeTheOffer(t *testing.T) {
	ttl := signedTestEnvelope(t, &envelope.Envelope{Type: "data", Topic: "fix1:ttl", Payload: "x", TTL: 7200, Timestamp: 1766448000})
	big := signedTestEnvelope(t, &envelope.Envelope{Type: "data", Topic: "fix1:size", Payload: strings.Repeat("x", 2000), Durable: true, Timestamp: 1766448000})
	valid := signedTestEnvelope(t, &envelope.Envelope{Type: "data", Topic: "fix1:ok", Payload: "ok", Durable: true, Timestamp: 1766448000})
	beef := buildValidBEEF(t)
	for _, tc := range []struct {
		name    string
		noStore bool
		step    sdk411Step
		valid   sdk411Step
		status  int
		body    string
	}{
		{"data TTL over the maximum", false, sdk411StepOf("POST", "/data", "application/json", ttl), sdk411StepOf("POST", "/data", "application/json", valid), 422, "envelope rejected"},
		{"data payload over the durable size", false, sdk411StepOf("POST", "/data", "application/json", big), sdk411StepOf("POST", "/data", "application/json", valid), 422, "envelope rejected"},
		{"data without an envelope store", true, sdk411StepOf("POST", "/data", "application/json", valid), sdk411Step{}, 503, "envelope store not configured"},
		{"broadcast hex that is no BEEF", false, sdk411StepOf("POST", "/broadcast", "application/json", []byte(`{"beef":"00ff00ff"}`)), sdk411StepOf("POST", "/broadcast", "application/octet-stream", beef), 422, `"confidence":"invalid"`},
		{"broadcast raw bytes that are no BEEF", false, sdk411StepOf("POST", "/broadcast", "application/octet-stream", []byte{0xde, 0xad, 0xbe, 0xef}), sdk411StepOf("POST", "/broadcast", "application/octet-stream", beef), 422, `"confidence":"invalid"`},
		{"broadcast over the beefscan limits", false, sdk411StepOf("POST", "/broadcast", "application/octet-stream", emptyTxsBEEF(beefscan.Default.Txs+1)), sdk411StepOf("POST", "/broadcast", "application/octet-stream", beef), 422, beefscan.Code},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, node := newSDK411FixtureWith(t, func(c *ServerConfig) {
				if tc.noStore {
					c.EnvelopeStore = nil
				} else {
					store, err := envelope.NewStore(t.TempDir(), 3600, 1000)
					require.NoError(t, err)
					t.Cleanup(func() { _ = store.Close() })
					c.EnvelopeStore = store
				}
			})
			customer := payingClient(t, brc105BuiltValid)
			client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
			refused := client.send(tc.step)
			require.Equal(t, tc.status, refused.status, refused.body)
			require.Contains(t, refused.body, tc.body)
			require.Empty(t, refused.header.Get(headerBRC105Prefix), "no 402 is issued")
			require.Empty(t, refused.header.Get(headerBRC105Transports))
			require.Zero(t, node.inserted.Load(), "nothing is settled")
			if tc.valid.Method == "" {
				return
			}
			for _, transport := range []string{"header", "multipart"} {
				offer := client.send(tc.valid)
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
				before := node.inserted.Load()
				paid := client.send(sdk411PaidStep(tc.step, transport, payment))
				require.Equal(t, tc.status, paid.status, "%s: %s", transport, paid.body)
				require.Contains(t, paid.body, tc.body)
				require.Equal(t, before+1, node.inserted.Load(), "%s: a payment buys one attempt", transport)
			}
		})
	}
}

// The checks before the offer leave a servable request's 402 unchanged.
func TestServableRequestsStillGetTheOffer(t *testing.T) {
	f, _ := newSDK411Fixture(t)
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	valid := signedTestEnvelope(t, &envelope.Envelope{Type: "data", Topic: "fix1:ok", Payload: fmt.Sprintf("%x", nonce), TTL: 60, Timestamp: 1766448000})
	client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
	for _, step := range []sdk411Step{
		sdk411StepOf("POST", "/data", "application/json", valid),
		sdk411StepOf("POST", "/broadcast", "application/octet-stream", buildValidBEEF(t)),
	} {
		offer := client.send(step)
		require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
		require.Equal(t, "header, multipart", offer.header.Get(headerBRC105Transports))
	}
}

// Fix 2 item 1: the offer rate limiter runs before the pre-offer BEEF parse, so
// a signed, unpaid caller past its burst cannot make the node parse BEEF. Within
// the burst the refusal still comes before any 402.
func TestOfferLimiterRunsBeforeThePreOfferParse(t *testing.T) {
	f, node := newSDK411Fixture(t)
	// A one-token limiter without refill: the first request takes the token.
	f.srv.paymentGate.issueLimiter = &RateLimiter{burst: 1, buckets: make(map[rateLimiterKey]*bucket)}
	client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
	invalid := sdk411StepOf("POST", "/broadcast", "application/octet-stream", []byte{0xde, 0xad, 0xbe, 0xef})

	within := client.send(invalid)
	require.Equal(t, 422, within.status, within.body)
	require.Contains(t, within.body, `"confidence":"invalid"`)
	require.Empty(t, within.header.Get(headerBRC105Prefix))

	for range 3 {
		past := client.send(invalid)
		require.Equal(t, http.StatusPaymentRequired, past.status, "the limiter's answer, never the structure refusal: %s", past.body)
		require.NotContains(t, past.body, `"confidence":"invalid"`, "the BEEF is never parsed")
		require.Empty(t, past.header.Get(headerBRC105Prefix), "no BRC-105 offer is issued")
		require.Empty(t, past.header.Get(headerBRC105Transports))
	}
	require.Zero(t, node.inserted.Load(), "nothing is settled")
}
