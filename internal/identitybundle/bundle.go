package identitybundle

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
	PayloadVersion         = uint16(1)
	HeaderSize             = 60
	identityArgonTime      = uint32(3)
	identityArgonMemoryKiB = uint32(64 * 1024)
	identityArgonThreads   = uint8(4)
	identityKeySize        = uint8(32)
	MaxBundleSize          = 16 << 20
	MaxFileSize            = 8 << 20
	identityMaxFiles       = 16
	MinPassphrase          = 12
	CanonicalRoot          = "/etc/anvil"
)

var identityMagic = [8]byte{'A', 'N', 'V', 'I', 'L', 'I', 'D', '\n'}

type Header struct {
	Version   uint16
	Time      uint32
	MemoryKiB uint32
	Threads   uint8
	KeySize   uint8
	Salt      [16]byte
	Nonce     [chacha20poly1305.NonceSizeX]byte
}

type Payload struct {
	Version     uint16    `json:"version"`
	Node        string    `json:"node"`
	Mode        string    `json:"mode"`
	IdentityPub string    `json:"identity_public_key"`
	IdentityWIF []byte    `json:"identity_wif"`
	CreatedAt   time.Time `json:"created_at"`
	Files       []File    `json:"files"`
}

type File struct {
	Path     string `json:"path"`
	Mode     uint32 `json:"mode"`
	Contents []byte `json:"contents"`
}

func NewHeader() (Header, error) {
	h := Header{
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

func (h Header) Marshal() []byte {
	b := make([]byte, HeaderSize)
	copy(b[:8], identityMagic[:])
	binary.BigEndian.PutUint16(b[8:10], h.Version)
	binary.BigEndian.PutUint32(b[10:14], h.Time)
	binary.BigEndian.PutUint32(b[14:18], h.MemoryKiB)
	b[18], b[19] = h.Threads, h.KeySize
	copy(b[20:36], h.Salt[:])
	copy(b[36:60], h.Nonce[:])
	return b
}

func ParseHeader(raw []byte) (Header, error) {
	var h Header
	if len(raw) < HeaderSize {
		return h, fmt.Errorf("truncated identity bundle header: got %d bytes, need %d", len(raw), HeaderSize)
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

func validateIdentityKDF(h Header) error {
	if h.Time < 1 || h.Time > 10 || h.MemoryKiB < 8*1024 || h.MemoryKiB > 256*1024 || h.Threads < 1 || h.Threads > 16 || h.KeySize != identityKeySize {
		return errors.New("identity bundle KDF parameters are outside safe bounds")
	}
	return nil
}

func Seal(payload *Payload, passphrase []byte) ([]byte, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.New("encode identity bundle payload")
	}
	defer Wipe(plain)
	h, err := NewHeader()
	if err != nil {
		return nil, err
	}
	header := h.Marshal()
	key := argon2.IDKey(passphrase, h.Salt[:], h.Time, h.MemoryKiB, h.Threads, uint32(h.KeySize))
	defer Wipe(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, errors.New("initialize identity bundle cipher")
	}
	return append(header, aead.Seal(nil, h.Nonce[:], plain, header)...), nil
}

func Open(raw, passphrase []byte) (*Payload, error) {
	if len(raw) > MaxBundleSize {
		return nil, errors.New("identity bundle is too large")
	}
	h, err := ParseHeader(raw)
	if err != nil {
		return nil, err
	}
	if len(raw) < HeaderSize+chacha20poly1305.Overhead {
		return nil, errors.New("truncated identity bundle ciphertext")
	}
	header := raw[:HeaderSize]
	key := argon2.IDKey(passphrase, h.Salt[:], h.Time, h.MemoryKiB, h.Threads, uint32(h.KeySize))
	defer Wipe(key)
	plain, err := OpenCiphertext(key, h.Nonce[:], header, raw[HeaderSize:])
	if err != nil {
		return nil, errors.New("decrypt identity bundle: authentication failed (wrong passphrase or damaged file)")
	}
	defer Wipe(plain)
	var payload Payload
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		WipePayload(&payload)
		return nil, errors.New("identity bundle payload is not valid JSON")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		WipePayload(&payload)
		return nil, errors.New("identity bundle payload has trailing data")
	}
	if err := ValidatePayload(&payload); err != nil {
		WipePayload(&payload)
		return nil, err
	}
	return &payload, nil
}

// Kept small and separate so a test proves the serialized header, not merely
// the salt and nonce's cryptographic effects, is authenticated as AEAD data.
func OpenCiphertext(key, nonce, header, ciphertext []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nonce, ciphertext, header)
}

func ValidatePayload(p *Payload) error {
	if p.Version != PayloadVersion {
		return fmt.Errorf("unsupported identity payload version %d", p.Version)
	}
	if !ValidNode(p.Node) {
		return errors.New("identity bundle has an invalid node name")
	}
	p.Mode = NormalizedMode(p.Mode)
	if p.Mode != "standard" && p.Mode != "gateway" {
		return errors.New("identity bundle has an invalid node mode")
	}
	if len(p.Files) < 2 || len(p.Files) > identityMaxFiles {
		return errors.New("identity bundle has an invalid file count")
	}
	pub, err := PublicKey(p.IdentityWIF)
	if err != nil || pub != p.IdentityPub {
		return errors.New("identity WIF does not match the public key in the bundle")
	}
	allowed := allowedIdentityPaths(p.Node)
	seen := make(map[string]bool, len(p.Files))
	var envWIF []byte
	defer func() { Wipe(envWIF) }()
	var configMode string
	for i := range p.Files {
		f := &p.Files[i]
		if err := ValidatePath(f.Path); err != nil {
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
		if f.Mode&^0o777 != 0 || len(f.Contents) > MaxFileSize {
			return errors.New("identity bundle contains invalid file metadata")
		}
		if f.Path == EnvPath(p.Node) {
			values, _, parseErr := ParseEnv(f.Contents, false)
			if parseErr != nil {
				return parseErr
			}
			envWIF = append([]byte(nil), values.WIF...)
			canonical := BuildEnv(values)
			values.Wipe()
			Wipe(f.Contents)
			f.Contents = canonical
		}
		if f.Path == ConfigPath(p.Node) {
			cfg, configErr := ValidateConfig(f.Contents, f.Path, false)
			if configErr != nil {
				return configErr
			}
			configMode = NormalizedMode(cfg.Node.Mode)
		}
		if filepath.Base(f.Path) == "gateway-sites.conf" {
			err = ValidateSites(f.Contents)
			if err != nil {
				return err
			}
		}
	}
	if !seen[EnvPath(p.Node)] || !seen[ConfigPath(p.Node)] {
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

func ValidatePath(path string) error {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return errors.New("identity bundle contains a path with '..'")
		}
	}
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(CanonicalRoot, clean)
	if err != nil || !filepath.IsAbs(path) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("identity bundle contains a path outside /etc/anvil")
	}
	return nil
}

func PublicKey(wif []byte) (string, error) {
	key, err := ec.PrivateKeyFromWif(string(wif))
	if err != nil {
		return "", errors.New("invalid identity WIF")
	}
	defer WipePrivateKey(key)
	return hex.EncodeToString(key.PubKey().Compressed()), nil
}

func WIFInEnv(contents []byte) ([]byte, error) {
	values, _, err := ParseEnv(contents, false)
	if err != nil {
		return nil, err
	}
	defer values.Wipe()
	return append([]byte(nil), values.WIF...), nil
}

func ModeFromConfig(contents []byte) (string, error) {
	decoded, err := config.Parse(contents)
	if err != nil {
		return "", errors.New("node config is not valid")
	}
	mode := NormalizedMode(decoded.Node.Mode)
	if mode != "standard" && mode != "gateway" {
		return "", errors.New("node config has an invalid mode")
	}
	return mode, nil
}

func NormalizedMode(mode string) string {
	if mode == "" {
		return "standard"
	}
	return mode
}

func ValidNode(node string) bool {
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

func EnvPath(node string) string {
	return filepath.Join(CanonicalRoot, "node-"+node+".env")
}

func ConfigPath(node string) string {
	return filepath.Join(CanonicalRoot, "node-"+node+".toml")
}

func allowedIdentityPaths(node string) map[string]bool {
	return map[string]bool{
		EnvPath(node):    true,
		ConfigPath(node): true,
		filepath.Join(CanonicalRoot, "gateway-sites.conf"): true,
	}
}

func WipePayload(p *Payload) {
	Wipe(p.IdentityWIF)
	for i := range p.Files {
		Wipe(p.Files[i].Contents)
	}
}

func Wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func PassphraseLongEnough(passphrase []byte) bool {
	return utf8.Valid(passphrase) && utf8.RuneCount(passphrase) >= MinPassphrase
}
