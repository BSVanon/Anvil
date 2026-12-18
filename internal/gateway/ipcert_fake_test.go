package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

type fakeIPClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[chan time.Time]time.Time
	waits  chan time.Time
}

func newFakeIPClock() *fakeIPClock {
	return &fakeIPClock{
		now: time.Now().UTC().Truncate(time.Second), timers: make(map[chan time.Time]time.Time),
		waits: make(chan time.Time, 32),
	}
}

func (c *fakeIPClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeIPClock) After(at time.Time) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if c.now.Before(at) {
		c.timers[ch] = at
	} else {
		ch <- c.now
	}
	c.waits <- at
	return ch
}

func (c *fakeIPClock) advance(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
	for ch, due := range c.timers {
		if !at.Before(due) {
			ch <- at
			delete(c.timers, ch)
		}
	}
}

func awaitIPTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(15 * time.Second):
		t.Fatal("timed out awaiting IP certificate worker")
		var zero T
		return zero
	}
}

type fakeIPACME struct {
	clock         *fakeIPClock
	orders        atomic.Int64
	registrations atomic.Int64
	beforeOrder   func(context.Context, string) error
	onAccept      func(context.Context, *acme.Challenge) error
	wantEmail     string
}

func (f *fakeIPACME) Register(_ context.Context, account *acme.Account, prompt func(string) bool) (*acme.Account, error) {
	f.registrations.Add(1)
	if !prompt("https://ca.example/tos") {
		return nil, errors.New("terms rejected")
	}
	if f.wantEmail != "" && (len(account.Contact) != 1 || account.Contact[0] != "mailto:"+f.wantEmail) ||
		f.wantEmail == "" && len(account.Contact) != 0 {
		return nil, errors.New("unexpected ACME account contact")
	}
	return nil, acme.ErrAccountAlreadyExists
}

func (f *fakeIPACME) AuthorizeOrder(ctx context.Context, ids []acme.AuthzID, opts ...acme.OrderOption) (*acme.Order, error) {
	f.orders.Add(1)
	if len(ids) != 1 || ids[0].Type != "ip" || len(opts) != 1 {
		return nil, errors.New("unexpected IP order identifiers or options")
	}
	ip := ids[0].Value
	if f.beforeOrder != nil {
		if err := f.beforeOrder(ctx, ip); err != nil {
			return nil, err
		}
	}
	return &acme.Order{URI: ip, AuthzURLs: []string{ip}}, nil
}

func (*fakeIPACME) GetAuthorization(_ context.Context, ip string) (*acme.Authorization, error) {
	return &acme.Authorization{Identifier: acme.AuthzID{Type: "ip", Value: ip},
		Challenges: []*acme.Challenge{{Type: "dns-01"}, {Type: "http-01", Token: "token-" + ip}}}, nil
}
func (*fakeIPACME) HTTP01ChallengeResponse(token string) (string, error) {
	return token + ".response", nil
}
func (f *fakeIPACME) Accept(ctx context.Context, c *acme.Challenge) (*acme.Challenge, error) {
	if c.Type != "http-01" {
		return nil, errors.New("accepted non-HTTP challenge")
	}
	if f.onAccept != nil {
		return c, f.onAccept(ctx, c)
	}
	return c, nil
}
func (f *fakeIPACME) WaitAuthorization(ctx context.Context, ip string) (*acme.Authorization, error) {
	return f.GetAuthorization(ctx, ip)
}
func (*fakeIPACME) WaitOrder(_ context.Context, ip string) (*acme.Order, error) {
	return &acme.Order{URI: ip, FinalizeURL: ip}, nil
}
func (f *fakeIPACME) CreateCertFromOrder(_ context.Context, order *acme.Order, csrDER []byte, bundle bool) ([][]byte, string, error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, "", err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, "", err
	}
	if !bundle || len(csr.DNSNames) != 0 || len(csr.IPAddresses) != 1 || !csr.IPAddresses[0].Equal(net.ParseIP(order.FinalizeURL)) {
		return nil, "", errors.New("unexpected IP certificate CSR or bundle option")
	}
	now := f.clock.Now().Truncate(time.Second)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(f.orders.Load()), IPAddresses: csr.IPAddresses,
		NotBefore: now, NotAfter: now.Add(160 * time.Hour),
	}
	// The fake signs with an independent key, just as an ACME CA would.
	signer, err := ecdsa.GenerateKey(csr.PublicKey.(*ecdsa.PublicKey).Curve, rand.Reader)
	if err != nil {
		return nil, "", err
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, csr.PublicKey, signer)
	return [][]byte{der}, "", err
}

func fakeIPManager(t *testing.T, cfg IPCertConfig, fake *fakeIPACME) *IPCertManager {
	t.Helper()
	cfg.Profile = "shortlived"
	if cfg.Directory == "" {
		cfg.Directory = testIPCertDirectory
	}
	m, err := NewIPCertManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.clock = fake.clock
	m.client = func(*ecdsa.PrivateKey) ipACMEClient { return fake }
	return m
}

var (
	ipCertTestV4 = netip.MustParseAddr("198.51.100.10")
	ipCertTestV6 = netip.MustParseAddr("2001:db8::a")
)
