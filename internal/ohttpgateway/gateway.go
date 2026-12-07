// Package ohttpgateway owns the RFC 9458 private keys and cryptographic
// gateway operations. It does not dispatch HTTP requests or log request data.
package ohttpgateway

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/cloudflare/circl/hpke"
)

var (
	ErrInvalidRequest = errors.New("ohttp: invalid encapsulated request")
	ErrUnknownKey     = errors.New("ohttp: unknown key")
	ErrDecrypt        = errors.New("ohttp: request decryption failed")
	ErrKeyUnreadable  = errors.New("ohttp: key file is unreadable")
)

const keyFileName = "keys.json"

type Options struct {
	Grace     time.Duration
	PerMinute int
	Now       func() time.Time
	Random    io.Reader
	Warn      func(string)
}

type storedKey struct {
	ID   uint8  `json:"id"`
	Seed string `json:"seed"`
}

type storedKeys struct {
	Version  int        `json:"version"`
	Current  storedKey  `json:"current"`
	Previous *storedKey `json:"previous,omitempty"`
	GraceEnd int64      `json:"grace_end,omitempty"`
}

type key struct {
	stored storedKey
	config ohttp.PrivateConfig
}

type Status struct {
	CurrentID  uint8
	PreviousID *uint8
	GraceEnd   *time.Time
}

type Gateway struct {
	mu       sync.RWMutex
	path     string
	grace    time.Duration
	now      func() time.Time
	random   io.Reader
	warn     func(string)
	current  key
	previous *key
	graceEnd time.Time
	// nextErase is the earliest time a failed erase of the expired previous
	// key is attempted again, so a failing disk is not written on every request.
	nextErase time.Time

	limitMu    sync.Mutex
	limitStart time.Time
	limitUsed  int
	perMinute  int
}

type ResponseContext struct {
	context ohttp.DecapsulateRequestContext
}

func Open(dir string, opts Options) (*Gateway, error) {
	if opts.Grace <= 0 {
		return nil, errors.New("ohttp: key grace must be positive")
	}
	if opts.PerMinute <= 0 {
		return nil, errors.New("ohttp: per-minute limit must be positive")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Random == nil {
		opts.Random = rand.Reader
	}
	if opts.Warn == nil {
		opts.Warn = func(string) {}
	}
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	removeTemps(dir)
	g := &Gateway{path: filepath.Join(dir, keyFileName), grace: opts.Grace, now: opts.Now,
		random: opts.Random, warn: opts.Warn, perMinute: opts.PerMinute}
	raw, err := os.ReadFile(g.path)
	if errors.Is(err, os.ErrNotExist) {
		initial, createErr := g.newKey(nil)
		if createErr != nil {
			return nil, createErr
		}
		g.current = initial
		if err := g.persistLocked(); err != nil {
			return nil, err
		}
		return g, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: read failed", ErrKeyUnreadable)
	}
	if err := os.Chmod(g.path, fileMode); err != nil {
		return nil, fmt.Errorf("%w: protection failed", ErrKeyUnreadable)
	}
	if err := g.load(raw); err != nil {
		return nil, err
	}
	if err := g.dropExpiredPreviousLocked(); err != nil {
		return nil, err
	}
	return g, nil
}

func (g *Gateway) load(raw []byte) error {
	var stored storedKeys
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Version != 1 {
		return ErrKeyUnreadable
	}
	current, err := parseKey(stored.Current)
	if err != nil {
		return err
	}
	g.current = current
	if stored.Previous != nil {
		if stored.Previous.ID == stored.Current.ID {
			return ErrKeyUnreadable
		}
		previous, err := parseKey(*stored.Previous)
		if err != nil {
			return err
		}
		g.previous = &previous
		g.graceEnd = time.Unix(stored.GraceEnd, 0)
	}
	return nil
}

func parseKey(stored storedKey) (key, error) {
	seed, err := base64.RawStdEncoding.DecodeString(stored.Seed)
	if err != nil || len(seed) != hpke.KEM_X25519_HKDF_SHA256.Scheme().SeedSize() {
		return key{}, ErrKeyUnreadable
	}
	config, err := ohttp.NewConfigFromSeed(stored.ID, hpke.KEM_X25519_HKDF_SHA256,
		hpke.KDF_HKDF_SHA256, hpke.AEAD_AES128GCM, seed)
	if err != nil {
		return key{}, ErrKeyUnreadable
	}
	return key{stored: stored, config: config}, nil
}

func (g *Gateway) newKey(avoid map[uint8]struct{}) (key, error) {
	seed := make([]byte, hpke.KEM_X25519_HKDF_SHA256.Scheme().SeedSize())
	if _, err := io.ReadFull(g.random, seed); err != nil {
		return key{}, fmt.Errorf("ohttp: generate private key: %w", err)
	}
	var idRaw [1]byte
	for attempts := 0; ; attempts++ {
		if attempts == 256 {
			return key{}, errors.New("ohttp: no unused key ID available")
		}
		if _, err := io.ReadFull(g.random, idRaw[:]); err != nil {
			return key{}, fmt.Errorf("ohttp: generate key ID: %w", err)
		}
		if _, exists := avoid[idRaw[0]]; !exists {
			break
		}
	}
	stored := storedKey{ID: idRaw[0], Seed: base64.RawStdEncoding.EncodeToString(seed)}
	return parseKey(stored)
}

func (g *Gateway) persistLocked() error {
	record := storedKeys{Version: 1, Current: g.current.stored}
	if g.previous != nil {
		previous := g.previous.stored
		record.Previous = &previous
		record.GraceEnd = g.graceEnd.Unix()
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("ohttp: encode key file: %w", err)
	}
	committed, err := writeAtomic(g.path, append(raw, '\n'))
	if err != nil && committed {
		g.warn("OHTTP key file was replaced; a final permission or directory sync check failed")
		return nil
	}
	return err
}

// eraseRetryEvery spaces the attempts to erase an expired key after a failure.
const eraseRetryEvery = time.Minute

func (g *Gateway) dropExpiredPreviousLocked() error {
	if g.previous == nil || g.now().Before(g.graceEnd) {
		return nil
	}
	if g.now().Before(g.nextErase) {
		return nil
	}
	// The expired key leaves memory only once the erase is on disk, so a
	// failed erase is retried by the next call instead of being forgotten.
	expired, expiredEnd := g.previous, g.graceEnd
	g.previous, g.graceEnd = nil, time.Time{}
	if err := g.persistLocked(); err != nil {
		g.previous, g.graceEnd = expired, expiredEnd
		g.nextErase = g.now().Add(eraseRetryEvery)
		return err
	}
	g.nextErase = time.Time{}
	return nil
}

// previousLiveLocked reports whether the previous key is still in its grace
// window. A previous key whose grace has passed is never used or listed, even
// while its erase from the key file is still to be retried.
func (g *Gateway) previousLiveLocked() bool {
	return g.previous != nil && g.now().Before(g.graceEnd)
}

func (g *Gateway) Rotate() (Status, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	avoid := map[uint8]struct{}{g.current.stored.ID: {}}
	if g.previous != nil {
		avoid[g.previous.stored.ID] = struct{}{}
	}
	next, err := g.newKey(avoid)
	if err != nil {
		return Status{}, err
	}
	oldCurrent, oldPrevious, oldEnd := g.current, g.previous, g.graceEnd
	g.previous = &oldCurrent
	g.current = next
	g.graceEnd = g.now().Add(g.grace)
	if err := g.persistLocked(); err != nil {
		g.current, g.previous, g.graceEnd = oldCurrent, oldPrevious, oldEnd
		return Status{}, err
	}
	return g.statusLocked(), nil
}

func (g *Gateway) Status() Status {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.statusLocked()
}

func (g *Gateway) statusLocked() Status {
	status := Status{CurrentID: g.current.stored.ID}
	if g.previousLiveLocked() {
		id, end := g.previous.stored.ID, g.graceEnd
		status.PreviousID, status.GraceEnd = &id, &end
	}
	return status
}

func (g *Gateway) Configs() []byte {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return ohttp.NewDefaultGateway([]ohttp.PrivateConfig{g.current.config}).MarshalConfigs()
}

func (g *Gateway) Decapsulate(raw []byte) ([]byte, *ResponseContext, error) {
	if len(raw) < 7 || binary.BigEndian.Uint16(raw[1:3]) != uint16(hpke.KEM_X25519_HKDF_SHA256) ||
		binary.BigEndian.Uint16(raw[3:5]) != uint16(hpke.KDF_HKDF_SHA256) ||
		binary.BigEndian.Uint16(raw[5:7]) != uint16(hpke.AEAD_AES128GCM) {
		return nil, nil, ErrDecrypt
	}
	req, err := ohttp.UnmarshalEncapsulatedRequest(raw)
	if err != nil {
		return nil, nil, ErrInvalidRequest
	}
	g.mu.Lock()
	// A failed erase of the expired key is retried here on the next request
	// and does not refuse this one: the expired key is not offered below.
	_ = g.dropExpiredPreviousLocked()
	configs := []ohttp.PrivateConfig{g.current.config}
	if g.previousLiveLocked() {
		configs = append(configs, g.previous.config)
	}
	g.mu.Unlock()
	server := ohttp.NewDefaultGateway(configs)
	if !server.MatchesConfig(req) {
		return nil, nil, ErrUnknownKey
	}
	plain, context, err := server.DecapsulateRequest(req)
	if err != nil {
		return nil, nil, ErrDecrypt
	}
	return plain, &ResponseContext{context: context}, nil
}

// CheckKeyFile validates an existing key file without creating or changing it.
// A missing file is valid because Open creates the first key on startup.
func CheckKeyFile(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, keyFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrKeyUnreadable
	}
	g := &Gateway{}
	return g.load(raw)
}

func (c *ResponseContext) Encapsulate(raw []byte) ([]byte, error) {
	response, err := c.context.EncapsulateResponse(raw)
	if err != nil {
		return nil, errors.New("ohttp: response encryption failed")
	}
	return response.Marshal(), nil
}

func (g *Gateway) Allow() bool {
	g.limitMu.Lock()
	defer g.limitMu.Unlock()
	now := g.now()
	if g.limitStart.IsZero() || now.Sub(g.limitStart) >= time.Minute || now.Before(g.limitStart) {
		g.limitStart, g.limitUsed = now, 0
	}
	if g.limitUsed >= g.perMinute {
		return false
	}
	g.limitUsed++
	return true
}
