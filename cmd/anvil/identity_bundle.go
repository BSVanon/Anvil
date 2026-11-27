package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/config"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	identityFormatVersion  = uint16(1)
	identityPayloadVersion = uint16(1)
	identityHeaderSize     = 60
	identityArgonTime      = uint32(3)
	identityArgonMemoryKiB = uint32(64 * 1024)
	identityArgonThreads   = uint8(4)
	identityKeySize        = uint8(32)
	identityMaxBundleSize  = 16 << 20
	identityMaxFileSize    = 8 << 20
	identityMaxFiles       = 16
	identityMinPassphrase  = 12
	identityCanonicalRoot  = "/etc/anvil"
)

var identityMagic = [8]byte{'A', 'N', 'V', 'I', 'L', 'I', 'D', '\n'}

type identityHeader struct {
	Version   uint16
	Time      uint32
	MemoryKiB uint32
	Threads   uint8
	KeySize   uint8
	Salt      [16]byte
	Nonce     [chacha20poly1305.NonceSizeX]byte
}

type identityPayload struct {
	Version     uint16               `json:"version"`
	Node        string               `json:"node"`
	Mode        string               `json:"mode"`
	IdentityPub string               `json:"identity_public_key"`
	IdentityWIF []byte               `json:"identity_wif"`
	CreatedAt   time.Time            `json:"created_at"`
	Files       []identityBundleFile `json:"files"`
}

type identityBundleFile struct {
	Path     string `json:"path"`
	Mode     uint32 `json:"mode"`
	Contents []byte `json:"contents"`
}

func newIdentityHeader() (identityHeader, error) {
	h := identityHeader{
		Version: identityFormatVersion, Time: identityArgonTime,
		MemoryKiB: identityArgonMemoryKiB, Threads: identityArgonThreads,
		KeySize: identityKeySize,
	}
	if _, err := rand.Read(h.Salt[:]); err != nil {
		return h, fmt.Errorf("generate bundle salt: %w", err)
	}
	if _, err := rand.Read(h.Nonce[:]); err != nil {
		return h, fmt.Errorf("generate bundle nonce: %w", err)
	}
	return h, nil
}

func (h identityHeader) marshal() []byte {
	b := make([]byte, identityHeaderSize)
	copy(b[:8], identityMagic[:])
	binary.BigEndian.PutUint16(b[8:10], h.Version)
	binary.BigEndian.PutUint32(b[10:14], h.Time)
	binary.BigEndian.PutUint32(b[14:18], h.MemoryKiB)
	b[18], b[19] = h.Threads, h.KeySize
	copy(b[20:36], h.Salt[:])
	copy(b[36:60], h.Nonce[:])
	return b
}

func parseIdentityHeader(raw []byte) (identityHeader, error) {
	var h identityHeader
	if len(raw) < identityHeaderSize {
		return h, fmt.Errorf("truncated identity bundle header: got %d bytes, need %d", len(raw), identityHeaderSize)
	}
	if !bytes.Equal(raw[:8], identityMagic[:]) {
		return h, errors.New("not an Anvil identity bundle (bad magic)")
	}
	h.Version = binary.BigEndian.Uint16(raw[8:10])
	if h.Version != identityFormatVersion {
		return h, fmt.Errorf("unsupported identity bundle format version %d", h.Version)
	}
	h.Time = binary.BigEndian.Uint32(raw[10:14])
	h.MemoryKiB = binary.BigEndian.Uint32(raw[14:18])
	h.Threads, h.KeySize = raw[18], raw[19]
	copy(h.Salt[:], raw[20:36])
	copy(h.Nonce[:], raw[36:60])
	if err := validateIdentityKDF(h); err != nil {
		return h, err
	}
	return h, nil
}

func validateIdentityKDF(h identityHeader) error {
	if h.Time < 1 || h.Time > 10 || h.MemoryKiB < 8*1024 || h.MemoryKiB > 256*1024 || h.Threads < 1 || h.Threads > 16 || h.KeySize != identityKeySize {
		return errors.New("identity bundle KDF parameters are outside safe bounds")
	}
	return nil
}

func sealIdentityPayload(payload *identityPayload, passphrase []byte) ([]byte, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.New("encode identity bundle payload")
	}
	defer wipeBytes(plain)
	h, err := newIdentityHeader()
	if err != nil {
		return nil, err
	}
	header := h.marshal()
	key := argon2.IDKey(passphrase, h.Salt[:], h.Time, h.MemoryKiB, h.Threads, uint32(h.KeySize))
	defer wipeBytes(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, errors.New("initialize identity bundle cipher")
	}
	return append(header, aead.Seal(nil, h.Nonce[:], plain, header)...), nil
}

func openIdentityPayload(raw, passphrase []byte) (*identityPayload, error) {
	if len(raw) > identityMaxBundleSize {
		return nil, errors.New("identity bundle is too large")
	}
	h, err := parseIdentityHeader(raw)
	if err != nil {
		return nil, err
	}
	if len(raw) < identityHeaderSize+chacha20poly1305.Overhead {
		return nil, errors.New("truncated identity bundle ciphertext")
	}
	header := raw[:identityHeaderSize]
	key := argon2.IDKey(passphrase, h.Salt[:], h.Time, h.MemoryKiB, h.Threads, uint32(h.KeySize))
	defer wipeBytes(key)
	plain, err := openIdentityCiphertext(key, h.Nonce[:], header, raw[identityHeaderSize:])
	if err != nil {
		return nil, errors.New("decrypt identity bundle: authentication failed (wrong passphrase or damaged file)")
	}
	defer wipeBytes(plain)
	var payload identityPayload
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		wipeIdentityPayload(&payload)
		return nil, errors.New("identity bundle payload is not valid JSON")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		wipeIdentityPayload(&payload)
		return nil, errors.New("identity bundle payload has trailing data")
	}
	if err := validateIdentityPayload(&payload); err != nil {
		wipeIdentityPayload(&payload)
		return nil, err
	}
	return &payload, nil
}

// Kept small and separate so a test proves the serialized header, not merely
// the salt and nonce's cryptographic effects, is authenticated as AEAD data.
func openIdentityCiphertext(key, nonce, header, ciphertext []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nonce, ciphertext, header)
}

func validateIdentityPayload(p *identityPayload) error {
	if p.Version != identityPayloadVersion {
		return fmt.Errorf("unsupported identity payload version %d", p.Version)
	}
	if !validIdentityNode(p.Node) {
		return errors.New("identity bundle has an invalid node name")
	}
	p.Mode = normalizedIdentityMode(p.Mode)
	if p.Mode != "standard" && p.Mode != "gateway" {
		return errors.New("identity bundle has an invalid node mode")
	}
	if len(p.Files) < 2 || len(p.Files) > identityMaxFiles {
		return errors.New("identity bundle has an invalid file count")
	}
	pub, err := identityPublicKey(p.IdentityWIF)
	if err != nil || pub != p.IdentityPub {
		return errors.New("identity WIF does not match the public key in the bundle")
	}
	allowed := allowedIdentityPaths(p.Node)
	seen := make(map[string]bool, len(p.Files))
	var envWIF []byte
	defer func() { wipeBytes(envWIF) }()
	var configMode string
	for i := range p.Files {
		f := &p.Files[i]
		if err := validateIdentityPath(f.Path); err != nil {
			return err
		}
		if !allowed[f.Path] {
			return fmt.Errorf("identity bundle contains an unexpected settings path %q", f.Path)
		}
		if p.Mode != "gateway" && filepath.Base(f.Path) == "gateway-sites.conf" {
			return errors.New("standard-mode identity bundle must not contain the shared gateway sites file")
		}
		if seen[f.Path] {
			return errors.New("identity bundle contains a duplicate file path")
		}
		seen[f.Path] = true
		if f.Mode&^0o777 != 0 || len(f.Contents) > identityMaxFileSize {
			return errors.New("identity bundle contains invalid file metadata")
		}
		if f.Path == canonicalIdentityEnvPath(p.Node) {
			values, _, parseErr := parseIdentityEnv(f.Contents, false)
			if parseErr != nil {
				return parseErr
			}
			envWIF = append([]byte(nil), values.WIF...)
			canonical := buildIdentityEnv(values)
			values.wipe()
			wipeBytes(f.Contents)
			f.Contents = canonical
		}
		if f.Path == canonicalIdentityConfigPath(p.Node) {
			cfg, configErr := validateIdentityConfig(f.Contents, f.Path, false)
			if configErr != nil {
				return configErr
			}
			configMode = normalizedIdentityMode(cfg.Node.Mode)
		}
		if filepath.Base(f.Path) == "gateway-sites.conf" {
			err = validateIdentitySites(f.Contents)
			if err != nil {
				return err
			}
		}
	}
	if !seen[canonicalIdentityEnvPath(p.Node)] || !seen[canonicalIdentityConfigPath(p.Node)] {
		return errors.New("identity bundle is missing the node env or config file")
	}
	if !bytes.Equal(envWIF, p.IdentityWIF) {
		return errors.New("identity WIF in the env file does not match the bundle")
	}
	if configMode != p.Mode {
		return errors.New("node mode in the bundle does not match its config file")
	}
	return nil
}

func validateIdentityPath(path string) error {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return errors.New("identity bundle contains a path with '..'")
		}
	}
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(identityCanonicalRoot, clean)
	if err != nil || !filepath.IsAbs(path) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("identity bundle contains a path outside /etc/anvil")
	}
	return nil
}

func identityPublicKey(wif []byte) (string, error) {
	key, err := ec.PrivateKeyFromWif(string(wif))
	if err != nil {
		return "", errors.New("invalid identity WIF")
	}
	return hex.EncodeToString(key.PubKey().Compressed()), nil
}

func identityWIFInEnv(contents []byte) ([]byte, error) {
	values, _, err := parseIdentityEnv(contents, false)
	if err != nil {
		return nil, err
	}
	defer values.wipe()
	return append([]byte(nil), values.WIF...), nil
}

func identityModeFromConfig(contents []byte) (string, error) {
	decoded, err := config.Parse(contents)
	if err != nil {
		return "", errors.New("node config is not valid")
	}
	mode := normalizedIdentityMode(decoded.Node.Mode)
	if mode != "standard" && mode != "gateway" {
		return "", errors.New("node config has an invalid mode")
	}
	return mode, nil
}

func normalizedIdentityMode(mode string) string {
	if mode == "" {
		return "standard"
	}
	return mode
}

func validIdentityNode(node string) bool {
	if node == "" || node == "." || node == ".." {
		return false
	}
	for _, r := range node {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func canonicalIdentityEnvPath(node string) string {
	return filepath.Join(identityCanonicalRoot, "node-"+node+".env")
}

func canonicalIdentityConfigPath(node string) string {
	return filepath.Join(identityCanonicalRoot, "node-"+node+".toml")
}

func allowedIdentityPaths(node string) map[string]bool {
	return map[string]bool{
		canonicalIdentityEnvPath(node):                             true,
		canonicalIdentityConfigPath(node):                          true,
		filepath.Join(identityCanonicalRoot, "gateway-sites.conf"): true,
	}
}

func wipeIdentityPayload(p *identityPayload) {
	wipeBytes(p.IdentityWIF)
	for i := range p.Files {
		wipeBytes(p.Files[i].Contents)
	}
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func identityPassphraseLongEnough(passphrase []byte) bool {
	return utf8.Valid(passphrase) && utf8.RuneCount(passphrase) >= identityMinPassphrase
}
