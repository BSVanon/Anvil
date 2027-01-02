package handles

import (
	"errors"
	"time"
)

type Purpose uint8

const (
	PurposeDisplay Purpose = iota + 1
	PurposeValue
)

type Request struct {
	Handle           Handle
	Domain           Domain
	Certifier        string
	Purpose          Purpose
	MaxRevocationAge time.Duration
}

type Outcome uint8

const (
	OutcomeFound Outcome = iota + 1
	OutcomeUnavailable
)

type Reason string

const (
	ReasonNotReady           Reason = "not_ready"
	ReasonStoreError         Reason = "store_error"
	ReasonCandidateOverflow  Reason = "candidate_overflow"
	ReasonRevocationUnknown  Reason = "revocation_unknown"
	ReasonRevocationDisputed Reason = "revocation_disputed"
	ReasonAmbiguousBinding   Reason = "ambiguous_binding"
	ReasonCertificateProfile Reason = "certificate_profile"
	ReasonNoMessageBox       Reason = "no_messagebox"
	ReasonPeersUnconfirmed   Reason = "peers_unconfirmed"
	ReasonEvidenceChanged    Reason = "evidence_changed"
	ReasonBusy               Reason = "busy"
	ReasonTimeout            Reason = "timeout"
)

type RevocationEvidence struct {
	CheckedAt time.Time
	Agreeing  int
	Fresh     bool
}

type Evidence struct {
	DecidedAt  time.Time
	Revocation *RevocationEvidence
	NoStore    bool
}

type Binding struct {
	Handle                                  Handle
	Domain                                  Domain
	Certifier, IdentityKey                  string // 66 lowercase hex characters
	Certificate                             []byte // BRC-52 verifiable certificate JSON (D8 bytes)
	CertificateOutpoint, RevocationOutpoint string
	SerialNumber, MessageBox                string
}

type Result struct {
	Outcome  Outcome
	Reason   Reason // Empty only with OutcomeFound.
	Binding  *Binding
	Evidence Evidence
	stamp    *decisionStamp
}

var ErrInvalidRequest = errors.New("handles: invalid resolve request")

type Settings struct {
	RevocationMaxAge time.Duration
	TTL              time.Duration
	CheckTimeout     time.Duration
}

func (s Settings) Validate() error {
	if s.TTL < 0 || s.TTL > 86400*time.Second {
		return errors.New("handles: invalid resolve TTL")
	}
	if !validRevocationAge(s.RevocationMaxAge, s.TTL) {
		return errors.New("handles: invalid resolve revocation max age")
	}
	if s.CheckTimeout < time.Second || s.CheckTimeout > 8*time.Second {
		return errors.New("handles: invalid resolve check timeout")
	}
	return nil
}

// Validate checks a request against validated settings and returns its effective age.
func (r Request) Validate(settings Settings) (time.Duration, error) {
	handle, err := ParseHandle(string(r.Handle))
	if err != nil || handle != r.Handle {
		return 0, ErrInvalidRequest
	}
	domain, err := ParseDomain(string(r.Domain))
	if err != nil || domain != r.Domain {
		return 0, ErrInvalidRequest
	}
	if r.Certifier == "" || anchorKey(r.Certifier) != r.Certifier {
		return 0, ErrInvalidRequest
	}
	if r.Purpose != PurposeDisplay && r.Purpose != PurposeValue {
		return 0, ErrInvalidRequest
	}
	age := r.MaxRevocationAge
	if age == 0 {
		age = settings.RevocationMaxAge
	}
	if !validRevocationAge(age, settings.TTL) {
		return 0, ErrInvalidRequest
	}
	if r.Purpose == PurposeValue {
		age = min(age, 60*time.Second)
	}
	return age, nil
}

// BRC-169 §4.2 rule 4 bounds the age by a nonzero TTL. See
// docs/plans/v3110/SECTION_IDENTITY_RECORDS.md:1344-1346 for the resolver bounds.
func validRevocationAge(age, ttl time.Duration) bool {
	return age >= time.Second && age <= 300*time.Second && (ttl == 0 || age <= ttl)
}
