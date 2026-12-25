package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

type sidecarPaymentRequest struct {
	binding    string
	generation string
	offers     sidecarPaymentMethods
	// bodyHash is the digest the binding covers; the offer reads it to
	// decide its transports (sidecarKeepsShape).
	bodyHash [sha256.Size]byte
}

type sidecarPaymentKey struct{}

func sidecarRequestOf(r *http.Request) sidecarPaymentRequest {
	scope, _ := r.Context().Value(sidecarPaymentKey{}).(sidecarPaymentRequest)
	return scope
}

func bindSidecarRequest(r *http.Request, entry sidecar.Entry, identity string, bodyHash [sha256.Size]byte) sidecarPaymentRequest {
	// The recovery binding permits configuration edits to the same service,
	// while quotes also cover the exact generation in which they were issued.
	h := sha256.New()
	for _, part := range []string{entry.Instance(), entry.Name, entry.Upstream, entry.BasePath, entry.Auth, identity,
		r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(bodyHash[:])} {
		writePaymentBindingPart(h, part)
	}
	_ = entry.ForwardRequestHeaders(r.Header).Write(h)
	return sidecarPaymentRequest{binding: hex.EncodeToString(h.Sum(nil)), generation: entry.Revision(), bodyHash: bodyHash}
}

func (s sidecarPaymentRequest) challengeScope() string {
	digest := sha256.Sum256([]byte(s.generation + s.binding))
	return hex.EncodeToString(digest[:])
}

type sidecarPaymentRetry struct {
	price int64
	scope string
	found bool
}

func (pg *PaymentGate) sidecarRetry(r *http.Request, method sidecarPaymentMethods) sidecarPaymentRetry {
	if pg == nil {
		return sidecarPaymentRetry{}
	}
	binding := sidecarRequestOf(r).binding
	switch method {
	case sidecarBRC105:
		if pg.brc105 != nil {
			payment, err := parseBRC105RequestPayment(r)
			if err == nil {
				parsed, err := parseBRC121BEEF(payment.Transaction)
				if err == nil && parsed.Subject != nil && pg.brc105.prefixes.holdsTransaction(payment.DerivationPrefix, parsed.Subject.String()) {
					_, record, found := pg.brc105.recovery.lookup(parsed.Subject.String())
					if found && record.Generation != "" && !record.expired(pg.brc105.recovery.now()) {
						// A multipart attempt's record names the same scope
						// under its version tag (brc105RecoveryBinding).
						if strings.TrimPrefix(record.Request, brc105MultipartRecoveryVersion) == binding {
							return sidecarPaymentRetry{price: int64(record.Price), scope: record.Scope, found: true}
						}
						return sidecarPaymentRetry{found: true}
					}
				}
			}
		}
	case sidecarBRC121:
		if pg.brc121 != nil && r.Header.Get(HeaderBSVPayment) == "" && r.Header.Get(HeaderX402Proof) == "" {
			p, beef, err := readBRC121Headers(r.Header, pg.brc121.now())
			if err == nil && p.decodeBRC121BEEF(beef) == nil {
				record, found, err := pg.brc121.journal.lookup(p.txid.String())
				if found && err == nil && record.Generation != "" {
					if record.Binding == binding {
						return sidecarPaymentRetry{price: int64(record.Price), found: true}
					}
					return sidecarPaymentRetry{found: true}
				}
			}
		}
	case sidecarDirect:
		if _, tx, err := decodeDirectPaymentHeader(r.Header.Get(HeaderBSVPayment)); err == nil {
			_, payees, mismatch, found := pg.recoveries.lookup(*tx.TxID(), binding)
			if found {
				if !mismatch && len(payees) == 1 {
					return sidecarPaymentRetry{price: int64(payees[0].AmountSats), found: true}
				}
				return sidecarPaymentRetry{found: true}
			}
		}
	}
	return sidecarPaymentRetry{}
}

func withSidecarPaymentRequest(r *http.Request, scope sidecarPaymentRequest) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sidecarPaymentKey{}, scope))
}
