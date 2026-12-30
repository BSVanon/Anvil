package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

type ipCertState struct {
	Issuer              string    `json:"issuer"`
	AttemptDirectory    string    `json:"attempt_directory"`
	LastAttempt         time.Time `json:"last_attempt"`
	LastError           string    `json:"last_error"`
	NextAttempt         time.Time `json:"next_attempt"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
}

type ipCertStore struct {
	dir   string
	mu    sync.Mutex
	state map[string]ipCertState
}

func ipCertDir(dataDir string) string { return filepath.Join(dataDir, "acme-ip") }

func openIPCertStore(dataDir string) (*ipCertStore, error) {
	dir := ipCertDir(dataDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	return &ipCertStore{dir: dir}, nil
}

var (
	errIPCertInvalidState = errclass.Fixed("invalid IP certificate state")
	errIPCertMissingMap   = errclass.Fixed("missing IP certificate state map")
	errIPCertAccountPEM   = errclass.Fixed("invalid IP ACME account key PEM")
	errIPCertAccountCurve = errclass.Fixed("invalid IP ACME P-256 account key")
)

func readIPCertState(dir string) (map[string]ipCertState, error) {
	state := make(map[string]ipCertState)
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, errIPCertInvalidState
	}
	if state == nil {
		return nil, errIPCertMissingMap
	}
	return state, nil
}

func (s *ipCertStore) record(ip netip.Addr, state ipCertState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := ip.String()
	previous, existed := s.state[key]
	s.state[key] = state
	data, err := json.Marshal(s.state)
	if err == nil {
		err = writeIPCertFile(filepath.Join(s.dir, "state.json"), data)
	}
	if err != nil {
		if existed {
			s.state[key] = previous
		} else {
			delete(s.state, key)
		}
	}
	return err
}

func (s *ipCertStore) accountKey() (*ecdsa.PrivateKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.dir, "account.key")
	data, err := os.ReadFile(path)
	if err == nil {
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "EC PRIVATE KEY" || len(rest) != 0 {
			return nil, errIPCertAccountPEM
		}
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil || key.Curve != elliptic.P256() {
			return nil, errIPCertAccountCurve
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	data, err = ipKeyPEM(key)
	if err != nil {
		return nil, err
	}
	if err := writeIPCertFile(path, data); err != nil {
		return nil, err
	}
	return key, nil
}

func ipKeyPEM(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

func ipCertPath(dir string, ip netip.Addr) string {
	return filepath.Join(dir, strings.ReplaceAll(ip.String(), ":", "-")+".pem")
}

const ipCertDirectoryPEMType = "ACME DIRECTORY"

func loadIPCert(dir string, ip netip.Addr) (*tls.Certificate, string, error) {
	data, err := os.ReadFile(ipCertPath(dir, ip))
	if err != nil {
		return nil, "", err
	}
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return nil, "", errors.New("invalid IP certificate key pair")
	}
	if cert.Leaf == nil {
		cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, "", errors.New("invalid IP certificate leaf")
		}
	}
	if err := validateIPLeaf(cert.Leaf, ip); err != nil {
		return nil, "", err
	}
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == ipCertDirectoryPEMType {
			return &cert, string(block.Bytes), nil
		}
	}
	return &cert, "", nil
}

func validateIPLeaf(leaf *x509.Certificate, ip netip.Addr) error {
	if leaf == nil || len(leaf.IPAddresses) != 1 || !leaf.IPAddresses[0].Equal(ip.AsSlice()) ||
		len(leaf.DNSNames) != 0 || len(leaf.EmailAddresses) != 0 || len(leaf.URIs) != 0 {
		return fmt.Errorf("certificate leaf must have exactly %s as its IP SAN", ip)
	}
	return nil
}

func (s *ipCertStore) save(ip netip.Addr, key *ecdsa.PrivateKey, chain [][]byte, issuer string) error {
	data, err := ipKeyPEM(key)
	if err != nil {
		return err
	}
	for _, der := range chain {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	data = append(data, pem.EncodeToMemory(&pem.Block{Type: ipCertDirectoryPEMType, Bytes: []byte(issuer)})...)
	return writeIPCertFile(ipCertPath(s.dir, ip), data)
}

func writeIPCertFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	var syncErr error
	if writeErr == nil {
		syncErr = f.Sync()
	}
	if err := errors.Join(writeErr, syncErr, f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}

// IPCertStatus describes the current disk state for an IP certificate.
type IPCertStatus struct {
	IP        string
	NotBefore time.Time
	NotAfter  time.Time
	LastError string
}

// ReadIPCertStatus reads the local certificate and renewal state without
// creating files or contacting the certificate authority.
func ReadIPCertStatus(dataDir string, ips []string) []IPCertStatus {
	dir := ipCertDir(dataDir)
	state, stateErr := readIPCertState(dir)
	statuses := make([]IPCertStatus, 0, len(ips))
	for _, value := range ips {
		ip, err := netip.ParseAddr(value)
		if err != nil {
			continue
		}
		status := IPCertStatus{IP: value, LastError: state[ip.String()].LastError}
		if stateErr != nil {
			status.LastError = "could not read IP certificate renewal state"
		}
		if cert, _, err := loadIPCert(dir, ip); err == nil {
			status.NotBefore = cert.Leaf.NotBefore
			status.NotAfter = cert.Leaf.NotAfter
		}
		statuses = append(statuses, status)
	}
	return statuses
}
