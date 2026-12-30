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
	"net"
	"net/netip"

	"github.com/BSVanon/Anvil/internal/errclass"
	"golang.org/x/crypto/acme"
)

var (
	errIPCertAcceptTerms        = errclass.Fixed("gateway.acme_accept_tos must be true for IP certificate issuance")
	errIPCertLoadAccount        = errclass.Fixed("load IP ACME account")
	errIPCertRegisterAccount    = errclass.Fixed("register IP ACME account")
	errIPCertAuthorizeOrder     = errclass.Fixed("authorize IP ACME order")
	errIPCertWaitOrder          = errclass.Fixed("wait for IP ACME order")
	errIPCertFinalizeOrder      = errclass.Fixed("finalize IP ACME order")
	errIPCertEmptyChain         = errclass.Fixed("IP ACME order returned an empty certificate chain")
	errIPCertValidity           = errclass.Fixed("IP ACME order returned a certificate outside its validity period")
	errIPCertKeyMismatch        = errclass.Fixed("IP ACME certificate public key does not match CSR")
	errIPCertReadAuthorization  = errclass.Fixed("read IP ACME authorization")
	errIPCertWrongAuthorization = errclass.Fixed("IP ACME authorization does not match the order")
	errIPCertPrepareChallenge   = errclass.Fixed("prepare IP HTTP-01 challenge")
	errIPCertAcceptChallenge    = errclass.Fixed("accept IP HTTP-01 challenge")
	errIPCertWaitAuthorization  = errclass.Fixed("wait for IP HTTP-01 authorization")
	errIPCertNoChallenge        = errclass.Fixed("IP ACME authorization offers no HTTP-01 challenge")
)

func (m *IPCertManager) reportError(message string, err error) {
	m.reportErrorWithReason(message, err, "")
}

func (m *IPCertManager) reportErrorWithReason(message string, err error, reason string) {
	if m.cfg.Logger != nil {
		if reason == "" {
			reason = errclass.Reason(err)
		}
		m.cfg.Logger.Warn(message, "error_class", errclass.ErrorClass(err), "reason", reason)
	}
}

func (m *IPCertManager) register(ctx context.Context) (ipACMEClient, error) {
	if !m.cfg.AcceptTOS {
		return nil, errIPCertAcceptTerms
	}
	key, err := m.store.accountKey()
	if err != nil {
		if errclass.Reason(err) != "" {
			return nil, fmt.Errorf("%s: %w", errIPCertLoadAccount, err)
		}
		return nil, fmt.Errorf("%w: %w", errIPCertLoadAccount, err)
	}
	account := &acme.Account{}
	if m.cfg.Email != "" {
		account.Contact = []string{"mailto:" + m.cfg.Email}
	}
	client := m.client(key)
	if _, err := client.Register(ctx, account, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("%w: %w", errIPCertRegisterAccount, err)
	}
	return client, nil
}

func (m *IPCertManager) issue(ctx context.Context, ip netip.Addr, client ipACMEClient) (*tls.Certificate, error, string) {
	defer m.challenges.clear(ip)
	order, err := client.AuthorizeOrder(ctx, acme.IPIDs(ip.String()), acme.WithOrderIssuanceProfile(acme.ProfileName(m.cfg.Profile)))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errIPCertAuthorizeOrder, err), ""
	}
	for _, uri := range order.AuthzURLs {
		if err := m.authorize(ctx, ip, client, uri); err != nil {
			return nil, err, ""
		}
	}
	ready, err := client.WaitOrder(ctx, order.URI)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errIPCertWaitOrder, err), ""
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err, ""
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{IPAddresses: []net.IP{ip.AsSlice()}}, key)
	if err != nil {
		return nil, err, ""
	}
	// Keep the known order URI for CAs that omit Location on the
	// finalize response, including Pebble's asynchronous finalization.
	chain, _, err := client.CreateCertFromOrder(ctx, ready, csr, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errIPCertFinalizeOrder, err), ""
	}
	if len(chain) == 0 {
		return nil, errIPCertEmptyChain, ""
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return nil, err, "parse IP ACME leaf certificate"
	}
	if err := validateIPLeaf(leaf, ip); err != nil {
		return nil, err, "IP ACME leaf certificate SAN mismatch"
	}
	if !ipLeafUsable(leaf, m.clock.Now()) {
		return nil, errIPCertValidity, ""
	}
	publicKey, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !publicKey.Equal(&key.PublicKey) {
		return nil, errIPCertKeyMismatch, ""
	}
	return &tls.Certificate{Certificate: chain, PrivateKey: key, Leaf: leaf}, nil, ""
}

func (m *IPCertManager) authorize(ctx context.Context, ip netip.Addr, client ipACMEClient, uri string) error {
	auth, err := client.GetAuthorization(ctx, uri)
	if err != nil {
		return fmt.Errorf("%w: %w", errIPCertReadAuthorization, err)
	}
	authorizedIP, err := netip.ParseAddr(auth.Identifier.Value)
	if err != nil || auth.Identifier.Type != "ip" || authorizedIP != ip {
		return errIPCertWrongAuthorization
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
			return fmt.Errorf("%w: %w", errIPCertPrepareChallenge, err)
		}
		m.challenges.hold(ip, challenge.Token, response)
		if _, err := client.Accept(ctx, challenge); err != nil {
			return fmt.Errorf("%w: %w", errIPCertAcceptChallenge, err)
		}
		if _, err := client.WaitAuthorization(ctx, uri); err != nil {
			return fmt.Errorf("%w: %w", errIPCertWaitAuthorization, err)
		}
		return nil
	}
	return errIPCertNoChallenge
}
