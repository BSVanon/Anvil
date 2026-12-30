package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"golang.org/x/crypto/acme"
)

type ipACMEClient interface {
	Register(context.Context, *acme.Account, func(string) bool) (*acme.Account, error)
	AuthorizeOrder(context.Context, []acme.AuthzID, ...acme.OrderOption) (*acme.Order, error)
	GetAuthorization(context.Context, string) (*acme.Authorization, error)
	HTTP01ChallengeResponse(string) (string, error)
	Accept(context.Context, *acme.Challenge) (*acme.Challenge, error)
	WaitAuthorization(context.Context, string) (*acme.Authorization, error)
	WaitOrder(context.Context, string) (*acme.Order, error)
	CreateCertFromOrder(context.Context, *acme.Order, []byte, bool) ([][]byte, string, error)
}

type ipCertClock interface {
	Now() time.Time
	After(time.Time) <-chan time.Time
}

type systemIPCertClock struct{}

func (systemIPCertClock) Now() time.Time                      { return time.Now() }
func (systemIPCertClock) After(at time.Time) <-chan time.Time { return time.After(time.Until(at)) }

// IPCertConfig configures the separate ACME account and order workers for IPs.
type IPCertConfig struct {
	DataDir, Directory, Profile, Email string
	IPs                                []string
	AcceptTOS                          bool
	Logger                             *slog.Logger
	// HTTPClient reaches the ACME directory. Nil uses the node's Trusted
	// client (the operator configured the directory); never http.DefaultClient.
	HTTPClient *http.Client
}

// IPCertManager manages one certificate and renewal loop per API IP.
type IPCertManager struct {
	cfg        IPCertConfig
	store      *ipCertStore
	stateError error
	ips        []netip.Addr
	clock      ipCertClock
	client     func(*ecdsa.PrivateKey) ipACMEClient
	challenges ipCertChallenges
	start      sync.Once
	workers    sync.WaitGroup

	mu    sync.RWMutex
	certs map[netip.Addr]*tls.Certificate
}

func NewIPCertManager(cfg IPCertConfig) (*IPCertManager, error) {
	ips := make([]netip.Addr, 0, len(cfg.IPs))
	seen := make(APIIPSet, len(cfg.IPs))
	for _, value := range cfg.IPs {
		ip, err := netip.ParseAddr(value)
		if err != nil || ip.Zone() != "" || ip.Is4In6() {
			return nil, errors.New("invalid IP certificate address")
		}
		if _, exists := seen[ip]; exists {
			return nil, fmt.Errorf("duplicate IP certificate address %s", ip)
		}
		seen[ip] = struct{}{}
		ips = append(ips, ip)
	}
	store, err := openIPCertStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	store.state, err = readIPCertState(store.dir)
	// The operator configured this directory: reach it as a Trusted host, as
	// the domain-certificate client does (NewACMEManager), not through
	// http.DefaultClient, whose guard sends every origin the operator did not
	// name as a Public client (public HTTPS only).
	acmeHTTP := cfg.HTTPClient
	if acmeHTTP == nil {
		acmeHTTP = netguard.TrustedClient(netguard.Options{})
	}
	m := &IPCertManager{
		cfg: cfg, store: store, stateError: err, ips: ips, clock: systemIPCertClock{},
		client: func(key *ecdsa.PrivateKey) ipACMEClient {
			return &acme.Client{Key: key, DirectoryURL: cfg.Directory, HTTPClient: acmeHTTP}
		},
		challenges: ipCertChallenges{pending: make(map[netip.Addr]map[string]string)},
		certs:      make(map[netip.Addr]*tls.Certificate),
	}
	for _, ip := range ips {
		cert, issuer, err := loadIPCert(store.dir, ip)
		if err != nil {
			continue
		}
		m.certs[ip] = cert
		// Older PEMs have no issuer block and keep their JSON association.
		state := store.state[ip.String()]
		if m.stateError == nil && issuer != "" && issuer != state.Issuer {
			state.Issuer = issuer
			m.recordOutcome(ip, state)
			store.state[ip.String()] = state
		}
	}
	return m, nil
}

// Start schedules issuance and renewal until ctx is canceled.
func (m *IPCertManager) Start(ctx context.Context) {
	m.start.Do(func() {
		if m.stateError != nil {
			m.reportError("could not read IP certificate renewal state", m.stateError)
			return
		}
		m.store.mu.Lock()
		defer m.store.mu.Unlock()
		m.mu.RLock()
		defer m.mu.RUnlock()
		for _, ip := range m.ips {
			state := m.store.state[ip.String()]
			cert := m.certs[ip]
			m.workers.Go(func() { m.renew(ctx, ip, cert, state) })
		}
	})
}

func (m *IPCertManager) Wait() { m.workers.Wait() }

const ipCertInitialBackoff = 10 * time.Minute

func (m *IPCertManager) renew(ctx context.Context, ip netip.Addr, cert *tls.Certificate, state ipCertState) {
	var client ipACMEClient
	if state.AttemptDirectory != m.cfg.Directory {
		state.NextAttempt = time.Time{}
		state.ConsecutiveFailures = 0
	}
	for ctx.Err() == nil {
		due := state.NextAttempt
		if state.Issuer != "" && state.Issuer == m.cfg.Directory && cert != nil && ipLeafUsable(cert.Leaf, m.clock.Now()) {
			due = laterIPCertTime(due, ipCertRenewalTime(cert.Leaf))
		}
		if !m.waitUntil(ctx, due) || !m.beginAttempt(ctx, ip, &state) {
			return
		}
		orderCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		var err error
		if client == nil {
			client, err = m.register(orderCtx)
		}
		var next *tls.Certificate
		var reason string
		if err == nil {
			next, err, reason = m.issue(orderCtx, ip, client)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			state.NextAttempt = m.clock.Now().Add(ipCertBackoff(state.ConsecutiveFailures))
			state.LastError = err.Error()
			m.reportErrorWithReason("IP certificate issuance failed", err, reason)
			m.recordOutcome(ip, state)
			continue
		}
		cert = next
		m.mu.Lock()
		m.certs[ip] = cert
		m.mu.Unlock()
		m.saveIssued(ctx, ip, cert, &state)
	}
}

func (m *IPCertManager) waitUntil(ctx context.Context, due time.Time) bool {
	if m.clock.Now().Before(due) {
		select {
		case <-ctx.Done():
			return false
		case <-m.clock.After(due):
		}
	}
	return ctx.Err() == nil
}

func ipCertBackoff(failures int) time.Duration {
	return min(ipCertInitialBackoff<<min(failures-1, 6), 6*time.Hour)
}

func (m *IPCertManager) beginAttempt(ctx context.Context, ip netip.Addr, state *ipCertState) bool {
	if state.ConsecutiveFailures < math.MaxInt {
		state.ConsecutiveFailures = max(state.ConsecutiveFailures, 0) + 1
	}
	state.AttemptDirectory = m.cfg.Directory
	delay := ipCertBackoff(state.ConsecutiveFailures)
	for writeFailures := 1; ctx.Err() == nil; writeFailures++ {
		state.LastAttempt = m.clock.Now()
		state.NextAttempt = state.LastAttempt.Add(delay)
		err := m.store.record(ip, *state)
		if err == nil {
			return ctx.Err() == nil
		}
		m.reportError("could not persist IP certificate attempt", err)
		if !m.waitUntil(ctx, state.LastAttempt.Add(ipCertBackoff(writeFailures))) {
			return false
		}
	}
	return false
}

func (m *IPCertManager) recordOutcome(ip netip.Addr, state ipCertState) {
	if err := m.store.record(ip, state); err != nil {
		m.reportError("could not persist IP certificate renewal state", err)
	}
}

func (m *IPCertManager) saveIssued(ctx context.Context, ip netip.Addr, cert *tls.Certificate, state *ipCertState) {
	renewal := ipCertRenewalTime(cert.Leaf)
	unsavedFloor := laterIPCertTime(renewal, m.clock.Now().Add(ipCertInitialBackoff))
	saved := false
	for failures := 1; ctx.Err() == nil; failures++ {
		if !saved {
			err := m.store.save(ip, cert.PrivateKey.(*ecdsa.PrivateKey), cert.Certificate, m.cfg.Directory)
			if err != nil {
				state.NextAttempt = unsavedFloor
				state.LastError = fmt.Sprintf("write IP certificate: %v", err)
				m.reportError("could not write issued IP certificate", err)
			} else {
				saved = true
				state.Issuer = m.cfg.Directory
				state.LastError = ""
				state.ConsecutiveFailures = 0
				state.NextAttempt = m.clock.Now().Add(ipCertInitialBackoff)
			}
		}
		if err := m.store.record(ip, *state); err != nil {
			m.reportError("could not persist IP certificate renewal state", err)
		} else if saved {
			return
		}
		retry := m.clock.Now().Add(ipCertBackoff(failures))
		if renewal.Before(retry) {
			retry = renewal
		}
		if !m.waitUntil(ctx, retry) || !m.clock.Now().Before(renewal) {
			return
		}
	}
}

func laterIPCertTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

func ipCertRenewalTime(leaf *x509.Certificate) time.Time {
	return leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore)/2 + time.Nanosecond)
}

func ipLeafUsable(leaf *x509.Certificate, now time.Time) bool {
	return !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter)
}

func (m *IPCertManager) ipCertificate(local netip.Addr) *tls.Certificate {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := m.clock.Now()
	if cert := m.certs[local]; cert != nil && ipLeafUsable(cert.Leaf, now) {
		return cert
	}
	for _, ip := range m.ips {
		if cert := m.certs[ip]; cert != nil && ipLeafUsable(cert.Leaf, now) {
			return cert
		}
	}
	return nil
}
