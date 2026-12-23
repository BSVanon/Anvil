// Package certgate verifies certificates used for admission decisions.
package certgate

import (
	"container/list"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

const (
	maxAdmissions = 10000
	lazyRetry     = time.Minute
	watchOwner    = "certgate"
)

var (
	ErrRefused          = errors.New("certificate refused")
	ErrRevoked          = errors.New("certificate revoked")
	ErrAdmissionFull    = errors.New("certificate admission cache is full")
	ErrWatchUnavailable = errors.New("certificate revocation watch is unavailable")
	// ErrRestoredUnchecked is RestoreAdmission's report that it restored an
	// admission whose revocation check could not be made right now: the
	// admission stands, watched and pinned, and is checked again within a
	// minute. It is not a refusal; only ErrRevoked means revoke.
	ErrRestoredUnchecked = errors.New("certificate admission restored without a revocation check")
)

// SpendWatcher is the part of spendwatch.Watcher used by certificate admission.
type SpendWatcher interface {
	Check(context.Context, string) (bool, string, error)
	Watch(string, string) error
	Unwatch(string, string)
	OnSpent(string, func(string, string))
}

// Config configures one verifier shared by every certificate-gated use.
type Config struct {
	Certifiers       []string
	Types            []string
	RevealFields     map[string][]string
	AllowUnrevocable map[string]bool
	RevocationCheck  string
	Recheck          time.Duration
	Wallet           wallet.Interface
	Watcher          SpendWatcher
	Now              func() time.Time
	VerifySignature  func(context.Context, *certificates.Certificate) error
}

type cacheKey struct{ identity, typ, outpoint string }

type admission struct {
	outpoint string
	expires  time.Time
	// unchecked: the expiry stands only because a private-home pin kept the
	// admission through a revocation check that could not be made (strict
	// mode). The pin keeps its claim; AdmissionState does not count it.
	unchecked bool
}

// Gate verifies certificates, caches admissions, and coordinates revocation.
type Gate struct {
	wallet     wallet.Interface
	watch      SpendWatcher
	strict     bool
	recheck    time.Duration
	now        func() time.Time
	certifiers map[string]struct{}
	types      map[string]struct{}
	fields     map[string][]string
	unrev      map[string]bool

	mu          sync.Mutex
	cache       map[cacheKey]admission
	byIdentity  map[string]map[cacheKey]struct{} // cache keys by identity (Admitted)
	order       *list.List
	orderByKey  map[cacheKey]*list.Element
	byOutpoint  map[string]map[cacheKey]struct{}
	pinned      map[string]string
	hooks       map[string]func(string)
	verifySpend func(context.Context, string, string) (int, error)
	verifyCert  func(context.Context, *certificates.Certificate) error
	// outcomes holds each identity's last refusal (status.go), bounded.
	outcomes     map[string]*list.Element
	outcomeOrder *list.List
	// checks holds each revocation outpoint's provider check (provider.go).
	checks map[string]*providerCheck
	// recorded is the revocation record (revocation.go): every revocation
	// outpoint learned spent, whoever presented it, final for the life of
	// the process, bounded by maxRevocations and evicted oldest-refreshed
	// first.
	recorded      map[string]*list.Element
	recordedOrder *list.List
	// evictions counts the records evicted at maxRevocations: a check that
	// started at a lower count stores no admission (errCheckStale).
	evictions uint64
	// testRestoreStored, when set (tests only), runs in RestoreAdmission
	// once the admission is stored and before it is pinned.
	testRestoreStored func()

	verified   atomic.Int64
	refused    atomic.Int64
	revoked    atomic.Int64
	checkError atomic.Int64
	// checkFailed and watchFailed hold the latest provider check's and
	// spend-watch registration's outcome, for Readiness.
	checkFailed atomic.Bool
	watchFailed atomic.Bool
}

// New validates cfg and constructs a Gate. No network work happens here.
func New(cfg Config) (*Gate, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.Watcher == nil {
		return nil, errors.New("certgate: watcher is required")
	}
	if cfg.Recheck <= 0 {
		cfg.Recheck = time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.VerifySignature == nil {
		cfg.VerifySignature = func(ctx context.Context, cert *certificates.Certificate) error {
			return cert.Verify(ctx)
		}
	}
	g := &Gate{
		wallet: cfg.Wallet, watch: cfg.Watcher, strict: cfg.RevocationCheck != "lazy",
		recheck: cfg.Recheck, now: cfg.Now, certifiers: map[string]struct{}{},
		types: map[string]struct{}{}, fields: cfg.RevealFields, unrev: cfg.AllowUnrevocable,
		cache: map[cacheKey]admission{}, byIdentity: map[string]map[cacheKey]struct{}{},
		order: list.New(), orderByKey: map[cacheKey]*list.Element{},
		byOutpoint: map[string]map[cacheKey]struct{}{}, pinned: map[string]string{},
		hooks:      map[string]func(string){},
		verifyCert: cfg.VerifySignature,
		outcomes:   map[string]*list.Element{}, outcomeOrder: list.New(),
		checks:   map[string]*providerCheck{},
		recorded: map[string]*list.Element{}, recordedOrder: list.New(),
	}
	for _, raw := range cfg.Certifiers {
		b, err := hex.DecodeString(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("certgate: invalid certifier")
		}
		pk, err := ec.ParsePubKey(b)
		if err != nil {
			return nil, fmt.Errorf("certgate: invalid certifier")
		}
		g.certifiers[hex.EncodeToString(pk.Compressed())] = struct{}{}
	}
	for _, typ := range cfg.Types {
		if _, err := wallet.CertificateTypeFromBase64(typ); err != nil {
			return nil, fmt.Errorf("certgate: invalid certificate type")
		}
		g.types[typ] = struct{}{}
	}
	g.watch.OnSpent(watchOwner, g.onCandidateSpend)
	return g, nil
}

// ValidateConfig applies the same policy parsing used by New without
// requiring runtime dependencies such as a spend watcher.
func ValidateConfig(cfg Config) error {
	if len(cfg.Certifiers) == 0 || len(cfg.Types) == 0 {
		return errors.New("certgate: certifiers and types are required")
	}
	if cfg.RevocationCheck != "" && cfg.RevocationCheck != "strict" && cfg.RevocationCheck != "lazy" {
		return fmt.Errorf("certgate: invalid revocation check")
	}
	for _, raw := range cfg.Certifiers {
		b, err := hex.DecodeString(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("certgate: invalid certifier")
		}
		if _, err := ec.ParsePubKey(b); err != nil {
			return fmt.Errorf("certgate: invalid certifier")
		}
	}
	configuredTypes := make(map[string]struct{}, len(cfg.Types))
	for _, typ := range cfg.Types {
		if _, err := wallet.CertificateTypeFromBase64(typ); err != nil {
			return fmt.Errorf("certgate: invalid certificate type")
		}
		configuredTypes[typ] = struct{}{}
	}
	for typ := range cfg.RevealFields {
		if _, ok := configuredTypes[typ]; !ok {
			return fmt.Errorf("certgate: reveal fields contain an unconfigured certificate type")
		}
	}
	for typ := range cfg.AllowUnrevocable {
		if _, ok := configuredTypes[typ]; !ok {
			return fmt.Errorf("certgate: unrevocable policy contains an unconfigured certificate type")
		}
	}
	return nil
}

// RequestedCertificates returns the BRC-103 request represented by this gate.
func (g *Gate) RequestedCertificates() *utils.RequestedCertificateSet {
	req := &utils.RequestedCertificateSet{CertificateTypes: make(utils.RequestedCertificateTypeIDAndFieldList)}
	for raw := range g.certifiers {
		b, _ := hex.DecodeString(raw)
		pk, _ := ec.ParsePubKey(b)
		req.Certifiers = append(req.Certifiers, pk)
	}
	for typ := range g.types {
		id, _ := wallet.CertificateTypeFromBase64(typ)
		req.CertificateTypes[id] = append([]string(nil), g.fields[typ]...)
	}
	return req
}

// VerifyAny admits identity when at least one supplied certificate is valid.
func (g *Gate) VerifyAny(ctx context.Context, identity *ec.PublicKey, certs []*certificates.VerifiableCertificate) error {
	var watchErr error
	for _, cert := range certs[:min(len(certs), 8)] {
		if err := g.verify(ctx, identity, cert); err == nil {
			return nil
		} else if errors.Is(err, ErrWatchUnavailable) {
			watchErr = err
		}
	}
	g.refused.Add(1)
	if watchErr != nil {
		return watchErr
	}
	return ErrRefused
}

// Verify checks and caches one certificate for the authenticated identity.
func (g *Gate) Verify(ctx context.Context, identity *ec.PublicKey, cert *certificates.VerifiableCertificate) error {
	err := g.verify(ctx, identity, cert)
	if err != nil {
		g.refused.Add(1)
	}
	return err
}

func (g *Gate) verify(ctx context.Context, identity *ec.PublicKey, cert *certificates.VerifiableCertificate) error {
	if identity == nil || cert == nil {
		return g.reject("missing certificate or identity")
	}
	typ := string(cert.Type)
	if _, ok := g.types[typ]; !ok {
		return g.reject("certificate type is not configured")
	}
	certifier := hex.EncodeToString(cert.Certifier.Compressed())
	if _, ok := g.certifiers[certifier]; !ok {
		return g.reject("certificate certifier is not configured")
	}
	identityHex := hex.EncodeToString(identity.Compressed())
	if hex.EncodeToString(cert.Subject.Compressed()) != identityHex {
		return g.reject("certificate subject does not match authenticated identity")
	}
	if err := g.verifyCert(ctx, &cert.Certificate); err != nil {
		return g.reject("certificate signature is invalid")
	}
	if err := g.verifyFields(ctx, cert, g.fields[typ]); err != nil {
		return g.reject(err.Error())
	}
	if cert.RevocationOutpoint == nil {
		return g.reject("certificate has no revocation outpoint")
	}
	if isSentinel(cert.RevocationOutpoint.String()) {
		if !g.unrev[typ] {
			return g.reject("unrevocable certificate is not allowed")
		}
		if err := g.remember(cacheKey{identityHex, typ, ""}, "", g.now().Add(g.recheck)); err != nil {
			return g.reject(err.Error())
		}
		g.clearOutcome(identityHex)
		g.verified.Add(1)
		return nil
	}
	outpoint, ok := canonicalOutpoint(cert.RevocationOutpoint.String())
	if !ok {
		return g.reject("certificate revocation outpoint is invalid")
	}
	key := cacheKey{identityHex, typ, outpoint}
	if g.freshAdmission(key, outpoint, g.now()) {
		g.clearOutcome(identityHex)
		g.verified.Add(1)
		return nil
	}
	spent, since, err := g.check(ctx, outpoint)
	expires, found := g.now().Add(g.recheck), admit{since: since}
	if err != nil {
		g.noteCheckError(err)
		if g.strict {
			g.noteOutcome(identityHex, AdmissionUnchecked, key, true)
			return g.reject("revocation check failed")
		}
		// Lazy admission without a check: never over a recorded revocation.
		expires = g.now().Add(min(g.recheck, lazyRetry))
	} else if spent {
		g.revokeFound(outpoint)
		g.noteOutcome(identityHex, AdmissionRevoked, key, false)
		return g.reject(ErrRevoked.Error())
	}
	if err := g.watchOutpoint(outpoint); err != nil {
		g.noteOutcome(identityHex, AdmissionUnchecked, key, true)
		return fmt.Errorf("%w: %v", ErrWatchUnavailable, err)
	}
	if err := g.rememberSince(key, outpoint, expires, found); err != nil {
		g.unwatchIfUnused(outpoint)
		switch {
		case errors.Is(err, ErrRevoked):
			// Recorded revoked since this check started: it never admits.
			g.noteOutcome(identityHex, AdmissionRevoked, key, false)
			return g.reject(ErrRevoked.Error())
		case errors.Is(err, errCheckStale):
			g.noteOutcome(identityHex, AdmissionUnchecked, key, true)
			return g.reject("revocation check failed")
		}
		g.noteOutcome(identityHex, AdmissionUnchecked, key, true)
		return fmt.Errorf("%w: %v", ErrWatchUnavailable, err)
	}
	g.clearOutcome(identityHex)
	g.verified.Add(1)
	return nil
}

func (g *Gate) verifyFields(ctx context.Context, cert *certificates.VerifiableCertificate, required []string) error {
	if len(required) == 0 {
		return nil
	}
	for _, name := range required {
		if _, ok := cert.Keyring[wallet.CertificateFieldNameUnder50Bytes(name)]; !ok {
			return fmt.Errorf("required certificate field is missing")
		}
	}
	if g.wallet == nil {
		return errors.New("certificate field verifier is unavailable")
	}
	fields, err := cert.DecryptFields(ctx, g.wallet, false, "")
	if err != nil {
		return fmt.Errorf("required certificate field cannot be decrypted")
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return errors.New("required certificate field is missing")
		}
	}
	return nil
}

func (g *Gate) reject(reason string) error {
	return fmt.Errorf("%w: %s", ErrRefused, reason)
}

func isSentinel(outpoint string) bool {
	return outpoint == strings.Repeat("0", 64)+".0"
}
