package handles

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	CertificateType  = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8=" // BRC-169 §4.5
	MaxCandidateRows = 16
	maxFocusBEEF     = 1 << 20
)

type candidate struct {
	binding Binding
	revoke  transaction.Outpoint
	fact    revocationFact
	reason  Reason
}

func (r *Resolver) readCandidate(ctx context.Context, snap DecisionSnapshot, req Request, row CandidateRow) (*candidate, Reason) {
	if !r.work.acquireFocus(ctx) {
		return nil, ReasonTimeout
	}
	focus, err := func() (storage.Focus, error) {
		defer r.work.releaseFocus()
		return r.cfg.ReadFocus(ctx, snap, topics.IdentityTopicName, &row.Outpoint, storage.FocusOptions{
			WithTx: true, Public: true, MaxBEEF: maxFocusBEEF,
		})
	}()
	if err != nil {
		return nil, readErrorReason(ctx)
	}
	switch focus.Class {
	case storage.Protected:
		r.privateRows.Add(1)
		return nil, ""
	case storage.Spent, storage.Absent:
		return nil, ""
	case storage.Live:
		if focus.Tx == nil {
			return nil, ReasonStoreError
		}
	default:
		return nil, ReasonStoreError
	}

	checked, verdict := topics.CheckIdentityOutput(ctx, focus.Tx, row.Outpoint.Index)
	switch verdict.Kind {
	case topics.Transient:
		return nil, ReasonTimeout
	case topics.Admit:
	default:
		r.nonconforming.Add(1)
		return nil, ""
	}
	// BRC-169 §4.1 compares normalized fields and the requested certifier.
	handle, handleErr := ParseHandle(checked.Revealed["handle"])
	domain, domainErr := ParseDomain(checked.Revealed["domain"])
	if checked.Type != CertificateType || checked.Certifier != req.Certifier ||
		handleErr != nil || domainErr != nil || handle != req.Handle || domain != req.Domain {
		return nil, ""
	}
	if checked.Subject != row.Subject {
		return nil, ReasonStoreError
	}
	// BRC-52 §Revocation defines the zero outpoint as disabled.
	revoke := *checked.Cert.RevocationOutpoint
	if revoke == (transaction.Outpoint{}) {
		return nil, ""
	}
	c := &candidate{revoke: revoke, binding: Binding{
		Handle: req.Handle, Domain: req.Domain, Certifier: req.Certifier, IdentityKey: checked.Subject,
		CertificateOutpoint: row.Outpoint.String(), RevocationOutpoint: checked.RevocationOutpoint,
		SerialNumber: checked.SerialNumber,
	}}
	// Launch eligibility includes every signed field name, even if unrevealed.
	signedFields := make(map[string]string, len(checked.Cert.Fields))
	for name, value := range checked.Cert.Fields {
		signedFields[string(name)] = string(value)
	}
	if IsLaunchHandleSchema(signedFields) {
		c.binding.Certificate, err = r.encode(ctx, *checked.Cert)
		if err != nil {
			return nil, readErrorReason(ctx)
		}
	}
	return c, ""
}
