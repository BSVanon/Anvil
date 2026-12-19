package api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

func TestDirectCapacityRefusalDoesNotAuthorizeRecovery(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	var submits, services atomic.Int32
	client := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		submits.Add(1)
		return recoveryHTTPResponse(462, "inputs missing or spent"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: client})
	t.Cleanup(pg.close)
	pg.replays = newPaymentReplaySet(time.Hour, 1, time.Now)
	occupied := chainhash.DoubleHashH([]byte("in-flight payment"))
	if !pg.replays.begin(occupied) {
		t.Fatal("could not fill replay set")
	}
	first := serveDirectRecovery(pg, "/stats", ef, &services)
	pg.replays.end(occupied, false)
	if first.Code != http.StatusServiceUnavailable || codeOf(t, first) != codePaymentReplayFull || submits.Load() != 0 {
		t.Fatalf("capacity refusal = %d %s, submits=%d", first.Code, first.Body.String(), submits.Load())
	}
	retry := serveDirectRecovery(pg, "/stats", ef, &services)
	if retry.Code != http.StatusPaymentRequired || codeOf(t, retry) != codePaymentReplayed || submits.Load() != 1 || services.Load() != 0 {
		t.Fatalf("retry = %d %s, submits=%d services=%d", retry.Code, retry.Body.String(), submits.Load(), services.Load())
	}
}

func TestDirectRecoveryOnlyClaimOwnerMayPublish(t *testing.T) {
	payee, ef, txid := directK3Payment(t)
	id, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var posts, probes, services atomic.Int32
	client := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			probes.Add(1)
			return statusResponse(txid, "SEEN_ON_NETWORK", 0), nil
		}
		if posts.Add(1) == 1 {
			close(started)
			<-release
			return statusResponse(txid, "REJECTED", 0), nil
		}
		return recoveryHTTPResponse(462, "inputs missing or spent"), nil
	})
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: payee, ARCClient: client})
	t.Cleanup(pg.close)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- serveDirectRecovery(pg, "/stats", ef, &services) }()
	<-started
	collider := serveDirectRecovery(pg, "/stats", ef, &services)
	r := httptest.NewRequest(http.MethodGet, "/stats", nil)
	r.Host = "localhost"
	published, _, _, found := pg.recoveries.lookup(*id, paymentRequestBinding(r))
	close(release)
	final := <-first
	if collider.Code != http.StatusServiceUnavailable || final.Code != http.StatusPaymentRequired {
		t.Fatalf("colliding and final refusals = %d and %d", collider.Code, final.Code)
	}
	if !found || published != nil {
		t.Fatal("collider published a recovery while the claim owner was still submitting")
	}
	retry := serveDirectRecovery(pg, "/stats", ef, &services)
	if retry.Code != http.StatusPaymentRequired || codeOf(t, retry) != codePaymentReplayed ||
		services.Load() != 0 || posts.Load() != 2 || probes.Load() != 1 {
		t.Fatalf("retry = %d %s, services=%d, submissions=%d, probes=%d", retry.Code, retry.Body.String(), services.Load(), posts.Load(), probes.Load())
	}
}
