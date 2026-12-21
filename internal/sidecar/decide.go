package sidecar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	FilterUnavailableCode    = "ERR_SIDECAR_FILTER_UNAVAILABLE"
	FilterUnavailableMessage = "Sidecar filter temporarily unavailable."
	decisionTimeout          = 3 * time.Second
	lookupRequestCap         = 64 << 10
	lookupResponseCap        = 256 << 10
	filterResponseCap        = 64 << 10
	maxDecisionOutpoints     = 1000
)

var (
	ErrFilterUnavailable        = errors.New("sidecar filter temporarily unavailable")
	ErrLookupUnavailable        = errors.New("lookup service temporarily unavailable")
	ErrAdmissionRequestTooLarge = errors.New("sidecar admission request exceeds size cap")
)

// LookupDecision carries the BRC-24 question. The local decision reply carries
// only outpoints. The node owns membership checks and BEEF hydration.
func (r *Registry) LookupDecision(ctx context.Context, service string, query json.RawMessage) ([]string, bool, error) {
	b := r.binding(lookupBinding, service)
	if b == nil {
		return nil, false, nil
	}
	request := struct {
		Service string          `json:"service"`
		Query   json.RawMessage `json:"query"`
	}{service, query}
	var outpointReply []*string
	decided, err := waitForDecision(ctx, func() bool {
		return r.decide(ctx, b, "/anvil/lookup", request, lookupRequestCap, lookupResponseCap, "outpoints", &outpointReply) == nil
	})
	if err != nil {
		return nil, true, err
	}
	if !decided || outpointReply == nil || len(outpointReply) > maxDecisionOutpoints {
		return nil, true, ErrLookupUnavailable
	}
	outpoints := make([]string, 0, len(outpointReply))
	for _, outpoint := range outpointReply {
		if outpoint == nil {
			return nil, true, ErrLookupUnavailable
		}
		outpoints = append(outpoints, *outpoint)
	}
	return outpoints, true, nil
}

// AdmitOutputs narrows the declared topic manager's BRC-22 output indexes.
func (r *Registry) AdmitOutputs(ctx context.Context, topic string, beef *transaction.Beef, txid *chainhash.Hash, outputs []uint32) ([]uint32, error) {
	b := r.admissionFor(ctx, topic)
	if b == nil {
		return outputs, nil
	}
	previousPause := b.pause.Load()
	fail := func() ([]uint32, error) {
		if ctx.Err() == nil {
			b.pause.Store(time.Now().Add(decisionTimeout).UnixNano())
		}
		return nil, ErrFilterUnavailable
	}
	var admit []*uint32
	var decisionErr error
	var pressured bool
	decided, err := waitForDecision(ctx, func() bool {
		decisionErr, pressured = r.decideAdmission(ctx, b, topic, beef, txid, outputs, &admit)
		return decisionErr == nil
	})
	if err != nil {
		return nil, err
	}
	if pressured || errors.Is(decisionErr, ErrAdmissionRequestTooLarge) || errors.Is(decisionErr, engine.ErrInvalidTransaction) {
		return nil, decisionErr
	}
	if !decided || admit == nil {
		return fail()
	}
	allowed := make(map[uint32]bool, len(admit))
	for _, output := range admit {
		if output == nil {
			return fail()
		}
		allowed[*output] = true
	}
	b.pause.CompareAndSwap(previousPause, 0)
	kept := slices.DeleteFunc(slices.Clone(outputs), func(output uint32) bool { return !allowed[output] })
	if len(kept) == 0 {
		return nil, nil // The engine's SHIP gate treats nil as no outputs.
	}
	return kept, nil
}

func (r *Registry) decide(ctx context.Context, binding *decisionBinding, endpoint string, input any, requestCap, responseCap int, field string, output any) error {
	svc := binding.service
	if svc == nil {
		return ErrFilterUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, decisionTimeout)
	defer cancel()
	stop := context.AfterFunc(svc.generation, cancel)
	defer stop()
	if svc.generation.Err() != nil {
		return ErrFilterUnavailable
	}
	inFlight := binding.inFlight.Add(1)
	defer binding.inFlight.Add(-1)
	if inFlight > int32(svc.entry.MaxConcurrent) {
		return ErrFilterUnavailable
	}
	var body []byte
	if request, ok := input.(admissionRequest); ok {
		body = request.bytes()
	} else {
		var err error
		body, err = json.Marshal(input)
		if err != nil {
			return ErrFilterUnavailable
		}
	}
	if len(body) > requestCap {
		return ErrAdmissionRequestTooLarge
	}
	entry := svc.entry
	if !r.revisionCurrent(entry) {
		return ErrFilterUnavailable
	}
	secret, ok := r.secrets.forEntry(entry)
	if !ok {
		return ErrFilterUnavailable
	}
	path := strings.TrimSuffix((&url.URL{Path: entry.BasePath}).EscapedPath(), "/") + endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, entry.Upstream+path, bytes.NewReader(body))
	if err != nil {
		return ErrFilterUnavailable
	}
	id, err := randomHex(16)
	if err != nil {
		return ErrFilterUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	setSignedHeaders(req.Header, secret, Fields{
		Method: req.Method, Path: req.URL.EscapedPath(), RequestID: id,
		Timestamp: time.Now().Unix(), BodySHA256: sha256.Sum256(body),
	})
	resp, err := r.client.Do(req)
	if err != nil {
		return ErrFilterUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.ContentLength > int64(responseCap) {
		return ErrFilterUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(responseCap)+1))
	if err != nil || len(raw) > responseCap || !utf8.Valid(raw) {
		return ErrFilterUnavailable
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, _ := decoder.Token()
	key, _ := decoder.Token()
	if open != json.Delim('{') || key != field || decoder.Decode(output) != nil {
		return ErrFilterUnavailable
	}
	close, _ := decoder.Token()
	if close != json.Delim('}') || decoder.Decode(new(any)) != io.EOF ||
		ctx.Err() != nil || svc.generation.Err() != nil {
		return ErrFilterUnavailable
	}
	return nil
}
