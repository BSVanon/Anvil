package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// Default handles.confirm_min_peers in SECTION_IDENTITY_RECORDS.md's config table.
const identityTConfirmMinPeers = 2

func (p *identityTResolvePeers) exactQuorumSince(start int) bool {
	seen := make(map[int]bool)
	for _, request := range p.capture()[start:] {
		if request.exact {
			seen[request.peer] = true
		}
	}
	return len(seen) >= identityTConfirmMinPeers
}

func (p *identityTResolvePeers) confirmedSince(start int) error {
	return faultCheckRule("RR9", "two distinct peers did not receive the exact query", p.exactQuorumSince(start))
}

func identityTChangingPeers(f *identityTResolveFixture) error {
	p := newIdentityTResolvePeers(f)
	p.expect(f.query("unchanged-peers"), nil, identityTPeerExact)
	p.fullRound()
	control := f.resolve("unchanged-peers")
	if f.launch != nil {
		before, held := identityTRunHeld(f.t.Context(), f, "RR9", identityTLaunchHold, func() {
			f.setPeers(p.urls[0], p.urls[2])
		})
		if held != nil {
			return held
		}
		after := f.resolve(identityTTarget)
		return errors.Join(f.wantLaunchUnavailable("RR9", "unchanged peer-set control", control),
			f.wantLaunchUnavailable("RR9", "full round during peer-set change", before),
			f.wantLaunchUnavailable("RR9", "old round after peer-set change", after),
			f.launchAdmit(1, identityTTarget, "RR9"),
			f.launchAdmit(2, "unchanged-peers", "RR9"))
	}
	positive := errors.Join(identityTWant("RR9", "unchanged peers confirm absence", control, identityTNotFound),
		p.confirmedSince(0))
	p.expect(f.query(identityTTarget), nil, identityTPeerExact)
	witness := p.observeConfirmedReplies("RR9", identityTTarget)
	got, held := identityTRunHeld(f.t.Context(), f, "RR9", witness, func() {
		f.setPeers(p.urls[0], p.urls[2])
	})
	if held != nil {
		return errors.Join(positive, held)
	}
	afterHold := len(p.capture())
	again := f.resolve(identityTTarget)
	return errors.Join(positive, identityTWant("RR9", "peer set changed after confirmation", got, identityTUnavailable),
		f.missing("RR9", "old round cannot prove absence over a different peer set", again, "sync_stale"),
		faultCheckRule("RR9", "stale round reached peer confirmation", len(p.capture()) == afterHold))
}

func identityTIncompleteRound(f *identityTResolveFixture) error {
	p := newIdentityTResolvePeers(f)
	start := len(p.capture())
	p.fullRound()
	if f.launch != nil {
		reads := f.observeCandidateReads(identityTTarget)
		before := f.resolve(identityTTarget)
		repeated := f.launchMissAgain(identityTTarget, "repeated miss before the incomplete round", reads)
		p.failSecond.Store(true)
		p.round(p.urls[:2], 1, 1)
		after := f.resolve(identityTTarget)
		return errors.Join(f.wantLaunchUnavailable("RR9", "full round", before), repeated,
			f.wantLaunchUnavailable("RR9", "later incomplete round", after),
			f.launchAdmit(1, identityTTarget, "RR9"))
	}
	firstRequest := len(p.capture())
	before := f.resolve(identityTTarget)
	confirmed := p.confirmedSince(firstRequest)
	confirmedCount := len(p.capture())
	cached := f.resolve(identityTTarget)
	cacheHit := len(p.capture()) == confirmedCount
	p.failSecond.Store(true)
	p.round(p.urls[:2], 1, 1)
	count := len(p.capture())
	after := f.resolve(identityTTarget)
	return errors.Join(identityTWant("RR9", "full round can prove absence", before, identityTNotFound),
		faultCheckRule("RR9", "full GASP round reached peer confirmation before the resolve", firstRequest == start),
		confirmed,
		identityTWant("RR9", "cached miss before the incomplete round", cached, identityTNotFound),
		faultCheckRule("RR9", "confirmed miss was not cached before the incomplete round", cacheHit),
		f.missing("RR9", "later incomplete round invalidates the earlier full round", after, "sync_stale"),
		faultCheckRule("RR9", "incomplete round reached peer confirmation", len(p.capture()) == count))
}

func identityTExactConfirmation(f *identityTResolveFixture) error {
	p := newIdentityTResolvePeers(f)
	p.fullRound()
	probe := func(handle string, mode identityTPeerMode, item *lookup.OutputListItem) (identityTResolveResult, error) {
		p.expect(f.query(handle), item, mode)
		start := len(p.capture())
		got := f.resolve(handle)
		if f.launch != nil {
			return got, nil
		}
		return got, p.confirmedSince(start)
	}
	deferred, deferredVisits := probe("deferred", identityTPeerDeferred, nil)
	unversioned, unversionedVisits := probe("unversioned", identityTPeerUnversioned, nil)
	clean, cleanVisits := probe("exact-miss", identityTPeerExact, nil)
	omitted, omittedVisits := probe("omitted", identityTPeerOmitted, nil)

	makeItem := func(tx *transaction.Transaction) *lookup.OutputListItem {
		beef, err := tx.AtomicBEEF(false)
		require.NoError(f.t, err)
		return &lookup.OutputListItem{Beef: beef, OutputIndex: 0}
	}
	mixed := makeItem(f.resolveToken(f.t, f.funding, 2, strings.ToUpper(identityTTarget), strings.ToUpper(identityTDomain), false))
	exact, exactVisits := probe(identityTTarget, identityTPeerExact, mixed)
	var recovery error
	if f.launch != nil {
		for i, handle := range []string{"deferred", "unversioned", "exact-miss", "omitted", identityTTarget} {
			recovery = errors.Join(recovery, f.launchAdmit(uint32(i+2), handle, "RR9"))
		}
	}
	// Use the actual matching output. The certificate's revocation outpoint
	// is spent; the certificate output itself is live. Reopen to clear the
	// cached negative while keeping the same-branch revocation evidence.
	match := makeItem(f.admit(1, "capped", identityTDomain, false, false))
	f.mineRevocation(1)
	revoked, revokedVisits := probe("capped", identityTPeerExact, nil)
	f.restart()
	p.fullRound()
	capped, cappedVisits := probe("capped", identityTPeerCapped, match)
	uncapped, uncappedVisits := probe("capped", identityTPeerExact, match)

	if f.launch != nil {
		recovery = errors.Join(recovery, f.launchAdmit(7, "capped", "RR9"))
	}
	return errors.Join(recovery, deferredVisits, unversionedVisits, cleanVisits, omittedVisits, exactVisits, cappedVisits,
		revokedVisits, uncappedVisits,
		f.missing("RR9", "v3.10.3 deferred reply", deferred, "peers_unconfirmed"),
		f.missing("RR9", "unversioned ready empty list", unversioned, "peers_unconfirmed"),
		f.wantNegative("RR9", "clean versioned exact miss", clean, identityTNotFound),
		f.missing("RR9", "versioned answer with omissions", omitted, "peers_unconfirmed"),
		f.missing("RR9", "mixed-case exact binding at peer", exact, "peer_has_binding"),
		f.wantNegative("RR9", "revocation known before peer classification", revoked, identityTRevoked),
		f.missing("RR9", "populated capped page", capped, "peers_unconfirmed"),
		f.wantNegative("RR9", "same revoked match in a complete page confirms absence", uncapped, identityTRevoked))
}

func identityTPeerPrivacy(f *identityTResolveFixture) error {
	p := newIdentityTResolvePeers(f)
	p.fullRound()
	q := f.query("privacy-probe")
	token := f.admit(1, q.handle, q.domain, false, false)
	_, spender := f.mineRevocation(1)
	q.remoteAddr = "192.0.2.123:40001"
	q.header = http.Header{
		"X-Forwarded-For": {"192.0.2.124"},
		"Authorization":   {"Bearer fixture-auth-token"},
		"Cookie":          {"session=fixture-cookie"},
		"X-Test-Trace":    {"fixture-trace-value"},
		"User-Agent":      {"fixture-client-agent"},
	}
	p.expect(q, nil, identityTPeerExact)
	start := len(f.n.logs.String())
	got := f.resolver().resolve(f.t.Context(), q)
	var result error
	if f.launch == nil {
		result = identityTPeerPrivacyRequests(p, q)
	}
	logs := strings.ToLower(f.n.logs.String()[start:])
	serial := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	for _, identifying := range append([]string{q.handle, q.domain, q.certifier, "192.0.2.123", "192.0.2.124",
		f.funding.TxID().String(), token.TxID().String(), spender, identityTPoint(token, 0).String(), serial,
		hex.EncodeToString(f.subjectKey.Compressed()), identityTMessageBox}, p.urls...) {
		result = errors.Join(result, faultCheckRule("RR14", "identifying value appeared in Debug log capture",
			!strings.Contains(logs, strings.ToLower(strings.TrimPrefix(identifying, "https://")))))
	}
	if f.launch != nil {
		return errors.Join(result,
			f.wantLaunchUnavailable("RR12", "revoked privacy probe", got),
			f.wantLaunchUnavailable("RR14", "revoked privacy probe", got),
			f.launchAdmit(2, q.handle, "RR12", "RR14"))
	}
	return errors.Join(result, identityTWant("RR12", "exact quorum for a revoked binding", got, identityTRevoked),
		faultCheckRule("RR12", "confirmation did not reach distinct peers", p.exactQuorumSince(0)))
}

func identityTPeerPrivacyRequests(p *identityTResolvePeers, q identityTResolveRequest) error {
	captures := p.capture()
	outbound := p.originalRequests()
	result := faultCheckRule("RR12", "confirmation requests were not captured on both sides of the transport",
		len(captures) >= 2 && len(outbound) == len(captures))
	for _, request := range outbound {
		result = errors.Join(result, identityTPeerRequestPrivacy(request, q))
	}
	for _, capture := range captures {
		result = errors.Join(result, faultCheckRule("RR12", "confirmation request includes an unexpected target or URL query",
			capture.method == http.MethodPost && capture.path == "/lookup" && capture.query == ""))
		result = errors.Join(result, faultCheckRule("RR12", "confirmation body contains more than service and selectors",
			capture.exact && !identityTContainsRequester(string(capture.body), q)))
	}
	return result
}

func identityTPeerRequestPrivacy(capture identityTOutboundPeer, q identityTResolveRequest) error {
	// D-3.1-j permits exactly these application headers. HTTP machinery can
	// add transport headers independently of the caller's request.
	application := map[string]string{
		"content-type": "application/json", "accept": "application/json", "x-overlay-want-complete": "1",
	}
	transport := map[string]bool{"accept-encoding": true, "content-length": true, "user-agent": true}
	seen := make(map[string]int, len(application))
	result := faultCheckRule("RR12", "confirmation Host must be the peer's DNS authority",
		(capture.host == "" || capture.host == capture.authority) && capture.hostname != "" && net.ParseIP(capture.hostname) == nil &&
			!identityTContainsRequester(capture.host, q))
	for field, values := range capture.header {
		result = errors.Join(result, faultCheckRule("RR12", "client value in confirmation header name",
			!identityTContainsRequester(field, q)))
		name := strings.ToLower(field)
		if want, ok := application[name]; ok {
			seen[name]++
			result = errors.Join(result, faultCheckRule("RR12", "incorrect exact-query header value",
				len(values) == 1 && values[0] == want))
		} else {
			result = errors.Join(result, faultCheckRule("RR12", "unexpected confirmation header", transport[name]))
		}
		for _, value := range values {
			result = errors.Join(result, faultCheckRule("RR12", "client value in confirmation header",
				!identityTContainsRequester(value, q)))
		}
	}
	for name := range application {
		result = errors.Join(result, faultCheckRule("RR12", "exact-query header "+name+" must occur once", seen[name] == 1))
	}
	return result
}

func identityTContainsRequester(value string, q identityTResolveRequest) bool {
	address, _, _ := net.SplitHostPort(q.remoteAddr)
	if address != "" && strings.Contains(value, address) {
		return true
	}
	for _, values := range q.header {
		for _, clientValue := range values {
			marker := strings.TrimPrefix(strings.TrimPrefix(clientValue, "Bearer "), "session=")
			if marker != "" && strings.Contains(value, marker) {
				return true
			}
		}
	}
	return false
}

func identityTLegacyQueryOnly(raw []byte, q identityTResolveRequest) bool {
	var wire struct {
		Service string `json:"service"`
		Query   struct {
			Attributes struct {
				Handle string `json:"handle"`
				Domain string `json:"domain"`
			} `json:"attributes"`
			Certifiers []string `json:"certifiers"`
		} `json:"query"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&wire) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF && wire.Service == identityTService &&
		wire.Query.Attributes.Handle == q.handle && wire.Query.Attributes.Domain == q.domain &&
		len(wire.Query.Certifiers) == 1 && wire.Query.Certifiers[0] == q.certifier
}

func TestIdentityTResolvePeerFixture(t *testing.T) {
	f := newIdentityTResolveFixture(t, nil, 0)
	p := newIdentityTResolvePeers(f)
	q := f.query(identityTTarget)
	p.expect(q, nil, identityTPeerDeferred)
	p.fullRound()
	query, err := json.Marshal(map[string]any{
		"attributes": map[string]string{"handle": q.handle, "domain": q.domain}, "certifiers": []string{q.certifier},
	})
	require.NoError(t, err)
	wire, err := json.Marshal(lookup.LookupQuestion{Service: identityTService, Query: query})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.urls[0]+"/lookup", bytes.NewReader(wire))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Overlay-Want-Complete", "1")
	resp, err := netguard.PublicClient(netguard.Options{}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "true", resp.Header.Get(gaspstatus.TopicSyncDoneHeader))
	var answer lookup.LookupAnswer
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&answer))
	require.Equal(t, lookup.AnswerTypeFreeform, answer.Type)
	require.Equal(t, map[string]any{"deferred": true, "use": "identityKey", "since": "v3.0.0"}, answer.Result)
	captured := p.capture()
	require.Len(t, captured, 1)
	require.True(t, identityTLegacyQueryOnly(captured[0].body, q))
	require.False(t, identityTLegacyQueryOnly(append(bytes.Clone(captured[0].body), []byte(" {}")...), q))
	q.remoteAddr = "192.0.2.123:40001"
	original := p.originalRequests()
	require.Len(t, original, 1)
	require.NoError(t, identityTPeerRequestPrivacy(original[0], q))
	p.expect(q, nil, identityTPeerUnversioned)
	recorder := httptest.NewRecorder()
	p.lookup(recorder, httptest.NewRequest(http.MethodPost, p.urls[0]+"/lookup", bytes.NewReader(wire)), 0)
	require.Equal(t, "true", recorder.Header().Get(gaspstatus.TopicSyncDoneHeader))
	require.JSONEq(t, `{"type":"output-list","outputs":[]}`, recorder.Body.String())
	require.Len(t, p.capture(), 2)

	for _, tc := range []struct {
		name   string
		change func(*http.Request)
	}{
		{"original Host is an address", func(r *http.Request) { r.Host = "192.0.2.99" }},
		{"extra application header", func(r *http.Request) { r.Header.Set("X-Custom", "extra") }},
		{"missing Content-Type", func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"missing Accept", func(r *http.Request) { r.Header.Del("Accept") }},
		{"missing completeness request", func(r *http.Request) { r.Header.Del("X-Overlay-Want-Complete") }},
		{"duplicate application header", func(r *http.Request) { r.Header.Add("Accept", "application/json") }},
		{"client IP header", func(r *http.Request) { r.Header.Set("X-Client-IP", "192.0.2.99") }},
		{"requester in transport header", func(r *http.Request) { r.Header.Set("User-Agent", "requester=192.0.2.123") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := req.Clone(t.Context())
			probe.Body, err = req.GetBody()
			require.NoError(t, err)
			tc.change(probe)
			reply, err := netguard.PublicClient(netguard.Options{}).Do(probe)
			require.NoError(t, err)
			require.NoError(t, reply.Body.Close())
			require.Equal(t, http.StatusOK, reply.StatusCode)
			original := p.originalRequests()
			err = identityTPeerRequestPrivacy(original[len(original)-1], q)
			require.Error(t, err)
			typed, classifyErr := faultClassify(err, []string{"RR12"})
			require.NoError(t, classifyErr)
			require.Contains(t, typed, "RR12")
		})
	}
}
