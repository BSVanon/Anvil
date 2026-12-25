package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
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
			// Use the PEM issuer even if the JSON repair failed.
			store.state[ip.String()] = state
		}
	}
	return m, nil
}

// Start schedules issuance and renewal until ctx is canceled.
func (m *IPCertManager) Start(ctx context.Context) {
	m.start.Do(func() {
		if m.stateError != nil {
			m.reportError("could not read IP certificate renewal state", netip.Addr{}, m.stateError)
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

// Wait blocks until the workers started by Start exit.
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
		if err == nil {
			next, err = m.issue(orderCtx, ip, client)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			state.NextAttempt = m.clock.Now().Add(ipCertBackoff(state.ConsecutiveFailures))
			state.LastError = err.Error()
			m.reportError("IP certificate issuance failed", ip, err)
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
		m.reportError("could not persist IP certificate attempt", ip, err)
		if !m.waitUntil(ctx, state.LastAttempt.Add(ipCertBackoff(writeFailures))) {
			return false
		}
	}
	return false
}

func (m *IPCertManager) recordOutcome(ip netip.Addr, state ipCertState) {
	if err := m.store.record(ip, state); err != nil {
		m.reportError("could not persist IP certificate renewal state", ip, err)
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
				m.reportError("could not write issued IP certificate", ip, err)
			} else {
				saved = true
				state.Issuer = m.cfg.Directory
				state.LastError = ""
				state.ConsecutiveFailures = 0
				state.NextAttempt = m.clock.Now().Add(ipCertInitialBackoff)
			}
		}
		if err := m.store.record(ip, *state); err != nil {
			m.reportError("could not persist IP certificate renewal state", ip, err)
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

func (m *IPCertManager) reportError(message string, ip netip.Addr, err error) {
	if m.cfg.Logger != nil {
		m.cfg.Logger.Warn(message, "ip", ip, "error", err)
	}
}

func (m *IPCertManager) register(ctx context.Context) (ipACMEClient, error) {
	if !m.cfg.AcceptTOS {
		return nil, errors.New("gateway.acme_accept_tos must be true for IP certificate issuance")
	}
	key, err := m.store.accountKey()
	if err != nil {
		return nil, fmt.Errorf("load IP ACME account: %w", err)
	}
	account := &acme.Account{}
	if m.cfg.Email != "" {
		account.Contact = []string{"mailto:" + m.cfg.Email}
	}
	client := m.client(key)
	if _, err := client.Register(ctx, account, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("register IP ACME account: %w", err)
	}
	return client, nil
}

func (m *IPCertManager) issue(ctx context.Context, ip netip.Addr, client ipACMEClient) (*tls.Certificate, error) {
	defer m.challenges.clear(ip)
	order, err := client.AuthorizeOrder(ctx, acme.IPIDs(ip.String()), acme.WithOrderIssuanceProfile(acme.ProfileName(m.cfg.Profile)))
	if err != nil {
		return nil, fmt.Errorf("authorize IP ACME order: %w", err)
	}
	for _, uri := range order.AuthzURLs {
		if err := m.authorize(ctx, ip, client, uri); err != nil {
			return nil, err
		}
	}
	ready, err := client.WaitOrder(ctx, order.URI)
	if err != nil {
		return nil, fmt.Errorf("wait for IP ACME order: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{IPAddresses: []net.IP{ip.AsSlice()}}, key)
	if err != nil {
		return nil, err
	}
	// Keep the known order URI for CAs that omit Location on the
	// finalize response, including Pebble's asynchronous finalization.
	chain, _, err := client.CreateCertFromOrder(ctx, ready, csr, true)
	if err != nil {
		return nil, fmt.Errorf("finalize IP ACME order: %w", err)
	}
	if len(chain) == 0 {
		return nil, errors.New("IP ACME order returned an empty certificate chain")
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return nil, err
	}
	if err := validateIPLeaf(leaf, ip); err != nil {
		return nil, err
	}
	if !ipLeafUsable(leaf, m.clock.Now()) {
		return nil, errors.New("IP ACME order returned a certificate outside its validity period")
	}
	publicKey, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !publicKey.Equal(&key.PublicKey) {
		return nil, errors.New("IP ACME certificate public key does not match CSR")
	}
	return &tls.Certificate{Certificate: chain, PrivateKey: key, Leaf: leaf}, nil
}

func (m *IPCertManager) authorize(ctx context.Context, ip netip.Addr, client ipACMEClient, uri string) error {
	auth, err := client.GetAuthorization(ctx, uri)
	if err != nil {
		return fmt.Errorf("read IP ACME authorization: %w", err)
	}
	authorizedIP, err := netip.ParseAddr(auth.Identifier.Value)
	if err != nil || auth.Identifier.Type != "ip" || authorizedIP != ip {
		return errors.New("IP ACME authorization does not match the order")
	}
	if auth.Status == acme.StatusValid {
		return nil
	}
	for _, challenge := range auth.Challenges {
		if challenge.Type != "http-01" {
			continue
		}
		response, err := client.HTTP01ChallengeResponse(challenge.Token)
		if err != nil {
			return fmt.Errorf("prepare IP HTTP-01 challenge: %w", err)
		}
		m.challenges.hold(ip, challenge.Token, response)
		if _, err := client.Accept(ctx, challenge); err != nil {
			return fmt.Errorf("accept IP HTTP-01 challenge: %w", err)
		}
		if _, err := client.WaitAuthorization(ctx, uri); err != nil {
			return fmt.Errorf("wait for IP HTTP-01 authorization: %w", err)
		}
		return nil
	}
	return errors.New("IP ACME authorization offers no HTTP-01 challenge")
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
