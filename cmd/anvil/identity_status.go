package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

var (
	identityClient         = &http.Client{Timeout: 10 * time.Second, Transport: netguard.LocalTransport(netguard.Options{})}
	identityVerifyTimeout  = 90 * time.Second
	identityVerifyInterval = time.Second
	// identityVerifyAttempt bounds one /status request. It is separate from the
	// poll interval so a node that is slow to answer while it starts is still
	// given time to reply; the overall deadline above still applies.
	identityVerifyAttempt = 10 * time.Second
	identityVerifyWait    = func(ctx context.Context, delay time.Duration) bool {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}
)

func verifyRunningIdentity(configContents []byte, expected string) error {
	cfg, err := config.Parse(configContents)
	if err != nil {
		return errors.New("cannot read imported API settings")
	}
	addresses, err := identityStatusAddresses(cfg.Node.APIListen)
	if err != nil {
		return err
	}
	scheme := "http"
	var pinned *x509.Certificate
	if cfg.API.TLSCert != "" && cfg.API.TLSKey != "" {
		scheme = "https"
		pinned, err = readIdentityPinnedCertificate(cfg.API.TLSCert)
		if err != nil {
			return err
		}
	}
	client := identityStatusClient(pinned)
	ctx, cancel := context.WithTimeout(context.Background(), identityVerifyTimeout)
	defer cancel()
	var last error
	for {
		for _, address := range addresses {
			url := scheme + "://" + address + "/status"
			attemptCtx, attemptCancel := context.WithTimeout(ctx, identityVerifyAttempt)
			err := checkIdentityStatus(attemptCtx, client, url, expected)
			attemptCancel()
			if err == nil {
				return nil
			} else {
				last = err
			}
		}
		if !identityVerifyWait(ctx, identityVerifyInterval) {
			if last == nil {
				last = context.DeadlineExceeded
			}
			return fmt.Errorf("local /status did not report the imported identity within %s: %w", identityVerifyTimeout, last)
		}
	}
}

func identityStatusAddresses(listen string) ([]string, error) {
	if listen == "" {
		listen = "0.0.0.0:9333"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		if !strings.Contains(listen, ":") {
			host, port = "", listen
		} else {
			return nil, errors.New("imported config has an invalid api_listen address")
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil, errors.New("imported config has an invalid api_listen port")
	}
	var hosts []string
	switch host {
	case "", "0.0.0.0":
		hosts = []string{"127.0.0.1"}
	case "::":
		hosts = []string{"::1", "127.0.0.1"}
	default:
		hosts = []string{host}
	}
	addresses := make([]string, len(hosts))
	for i := range hosts {
		addresses[i] = net.JoinHostPort(hosts[i], port)
	}
	return addresses, nil
}

func identityListenPort(listen string) (string, error) {
	addresses, err := identityStatusAddresses(listen)
	if err != nil {
		return "", err
	}
	_, port, err := net.SplitHostPort(addresses[0])
	return port, err
}

func identityStatusClient(pinned *x509.Certificate) *http.Client {
	client := *identityClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if pinned == nil {
		return &client
	}
	transport := netguard.LocalTransport(netguard.Options{})
	if configured, ok := identityClient.Transport.(*http.Transport); ok {
		transport = configured.Clone()
	}
	client.Transport = transport
	pinLocalCertificate(transport, pinned)
	return &client
}

func pinLocalCertificate(transport *http.Transport, pinned *x509.Certificate) {
	transport.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // exact leaf pin below is the sole verification policy
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, pinned.Raw) {
				return errors.New("server leaf certificate does not match tls_cert")
			}
			return nil
		},
	}
}

func readIdentityPinnedCertificate(path string) (*x509.Certificate, error) {
	hostPath := path
	if filepath.IsAbs(path) {
		if rel, err := filepath.Rel(identityCanonicalRoot, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			hostPath = identityHostPath(path)
		}
	}
	data, _, err := readIdentityRegular(hostPath, "API TLS certificate", identityMaxFileSize)
	if err != nil {
		return nil, err
	}
	defer wipeBytes(data)
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("API tls_cert has no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("API tls_cert has an invalid first certificate")
	}
	return cert, nil
}

func checkIdentityStatus(ctx context.Context, client *http.Client, url, expected string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET local /status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("local /status returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return errors.New("local /status response could not be read")
	}
	if len(raw) > 1<<20 {
		return errors.New("local /status response exceeds 1 MiB")
	}
	var status struct {
		IdentityKey string `json:"identity_key"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return errors.New("local /status returned invalid JSON")
	}
	if status.IdentityKey != expected {
		return errors.New("local /status reported a different identity")
	}
	return nil
}
