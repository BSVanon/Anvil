package ohttpgateway

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/cloudflare/circl/hpke"
	"github.com/cloudflare/circl/kem"
)

func deterministicRandom(ids ...byte) *bytes.Reader {
	raw := make([]byte, 0, len(ids)*33)
	for i, id := range ids {
		raw = append(raw, bytes.Repeat([]byte{byte(i + 1)}, 32)...)
		raw = append(raw, id)
	}
	return bytes.NewReader(raw)
}

func firstConfig(t *testing.T, raw []byte) ohttp.PublicConfig {
	t.Helper()
	if len(raw) < 2 {
		t.Fatal("short config list")
	}
	n := int(raw[0])<<8 | int(raw[1])
	if n != len(raw)-2 {
		t.Fatalf("config length = %d, body = %d", n, len(raw)-2)
	}
	config, err := ohttp.UnmarshalPublicConfig(raw[2:])
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestKeysPersistProtectedAndRotateWithoutRepeatingIDs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ohttp")
	now := time.Unix(1_800_000_000, 0)
	gateway, err := Open(dir, Options{Grace: time.Hour, PerMinute: 2, Now: func() time.Time { return now }, Random: deterministicRandom(7, 9, 11)})
	if err != nil {
		t.Fatal(err)
	}
	before := firstConfig(t, gateway.Configs())
	if before.ID != 7 {
		t.Fatalf("initial ID = %d", before.ID)
	}
	status, err := gateway.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if status.CurrentID != 9 || status.PreviousID == nil || *status.PreviousID != 7 || status.CurrentID == *status.PreviousID {
		t.Fatalf("rotated status = %+v", status)
	}
	if status.GraceEnd == nil || !status.GraceEnd.Equal(now.Add(time.Hour)) {
		t.Fatalf("grace end = %v", status.GraceEnd)
	}
	graceClient := ohttp.NewDefaultClient(firstConfig(t, gateway.Configs()))
	graceRequest, _, err := graceClient.EncapsulateRequest([]byte("persisted previous key"))
	if err != nil {
		t.Fatal(err)
	}
	status, err = gateway.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if status.CurrentID != 11 || status.PreviousID == nil || *status.PreviousID != 9 || status.CurrentID == *status.PreviousID {
		t.Fatalf("second rotated status = %+v", status)
	}
	discovered := firstConfig(t, gateway.Configs())
	if discovered.ID != status.CurrentID {
		t.Fatalf("discovery key = %d, current = %d", discovered.ID, status.CurrentID)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, keyFileName): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("%s stat: %v", path, err)
			continue
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
		}
	}
	reopened, err := Open(dir, Options{Grace: time.Hour, PerMinute: 2, Now: func() time.Time { return now }, Random: deterministicRandom(11)})
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Status()
	if got.CurrentID != 11 || got.PreviousID == nil || *got.PreviousID != 9 || got.GraceEnd == nil || !got.GraceEnd.Equal(now.Add(time.Hour)) {
		t.Fatalf("reopened status = %+v", got)
	}
	reopenedConfig := firstConfig(t, reopened.Configs())
	if reopenedConfig.ID != discovered.ID || !bytes.Equal(reopenedConfig.PublicKeyBytes, discovered.PublicKeyBytes) {
		t.Fatal("reopened gateway did not preserve the current public configuration")
	}
	if plain, _, err := reopened.Decapsulate(graceRequest.Marshal()); err != nil || !bytes.Equal(plain, []byte("persisted previous key")) {
		t.Fatalf("reopened previous key = %q, err=%v", plain, err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("random unavailable") }

func TestOpenFailsForKeyCreationAndLoadErrors(t *testing.T) {
	opts := Options{Grace: time.Hour, PerMinute: 2, Random: failingReader{}}
	if _, err := Open(filepath.Join(t.TempDir(), "create"), opts); err == nil {
		t.Fatal("key creation failure was ignored")
	}
	dir := filepath.Join(t.TempDir(), "load")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFileName), []byte("not a key file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, Options{Grace: time.Hour, PerMinute: 2}); err == nil {
		t.Fatal("key load failure was ignored")
	}
}

func TestPreviousConfigExpiresAfterGraceAndNoReplayStoreExists(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	gateway, err := Open(dir, Options{Grace: time.Minute, PerMinute: 10, Now: func() time.Time { return now }, Random: deterministicRandom(1, 2)})
	if err != nil {
		t.Fatal(err)
	}
	oldClient := ohttp.NewDefaultClient(firstConfig(t, gateway.Configs()))
	request, _, err := oldClient.EncapsulateRequest([]byte("request"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := gateway.Decapsulate(request.Marshal()); err != nil {
		t.Fatalf("current key: %v", err)
	}
	if _, err := gateway.Rotate(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gateway.Decapsulate(request.Marshal()); err != nil {
		t.Fatalf("previous key in grace: %v", err)
	}
	// The same unpaid encapsulated request is deliberately accepted again.
	if _, _, err := gateway.Decapsulate(request.Marshal()); err != nil {
		t.Fatalf("unpaid replay was stored or refused: %v", err)
	}
	now = now.Add(time.Minute)
	if _, _, err := gateway.Decapsulate(request.Marshal()); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expired previous key error = %v", err)
	}
}

func TestPerMinuteBucket(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	gateway, err := Open(t.TempDir(), Options{Grace: time.Hour, PerMinute: 2, Now: func() time.Time { return now }, Random: deterministicRandom(1)})
	if err != nil {
		t.Fatal(err)
	}
	if !gateway.Allow() || !gateway.Allow() || gateway.Allow() {
		t.Fatal("bucket did not allow exactly two requests")
	}
	now = now.Add(time.Minute)
	if !gateway.Allow() {
		t.Fatal("bucket did not reset after one minute")
	}
}

func TestPerMinuteBucketConcurrent(t *testing.T) {
	gateway, err := Open(t.TempDir(), Options{Grace: time.Hour, PerMinute: 17, Random: deterministicRandom(1)})
	if err != nil {
		t.Fatal(err)
	}
	var admitted atomic.Int64
	var workers sync.WaitGroup
	for range 100 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if gateway.Allow() {
				admitted.Add(1)
			}
		}()
	}
	workers.Wait()
	if admitted.Load() != 17 {
		t.Fatalf("concurrent bucket admitted %d, want 17", admitted.Load())
	}
}

// TestRFC9458AppendixA fixes the RFC's key configuration, Binary HTTP
// request and response, encapsulated request, response nonce and encapsulated
// response against this gateway's decapsulation and encapsulation path.
func TestRFC9458AppendixA(t *testing.T) {
	decode := func(value string) []byte {
		raw, err := hex.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	secret := decode("3c168975674b2fa8e465970b79c8dcf09f1c741626480bd4c6162fc5b6a98e1a")
	configRaw := decode("01002031e1f05a740102115220e9af918f738674aec95f54db6e04eb705aae8e79815500080001000100010003")
	public, err := ohttp.UnmarshalPublicConfig(configRaw)
	if err != nil {
		t.Fatal(err)
	}
	private, err := hpke.KEM_X25519_HKDF_SHA256.Scheme().UnmarshalBinaryPrivateKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	// The pinned library intentionally exports only a seed constructor. The
	// RFC vector gives a raw X25519 private key, so this test-only layout shim
	// supplies that exact key to the otherwise public gateway API. The module
	// version is pinned, and this layout assertion changes with that pin.
	type privateConfigLayout struct {
		seed         []byte
		publicConfig ohttp.PublicConfig
		sk           kem.PrivateKey
		pk           kem.PublicKey
	}
	layout := privateConfigLayout{publicConfig: public, sk: private, pk: private.Public()}
	exact := *(*ohttp.PrivateConfig)(unsafe.Pointer(&layout)) //nolint:gosec // fixed test vector for a pinned dependency layout
	gateway := &Gateway{now: time.Now, current: key{config: exact}}
	if got := firstConfig(t, gateway.Configs()).Marshal(); !bytes.Equal(got, configRaw) {
		t.Fatalf("key config = %x, want %x", got, configRaw)
	}
	encRequest := decode("010020000100014b28f881333e7c164ffc499ad9796f877f4e1051ee6d31bad19dec96c208b4726374e469135906992e1268c594d2a10c695d858c40a026e7965e7d86b83dd440b2c0185204b4d63525")
	wantRequest := decode("00034745540568747470730b6578616d706c652e636f6d012f")
	plain, responseContext, err := gateway.Decapsulate(encRequest)
	if err != nil || !bytes.Equal(plain, wantRequest) {
		t.Fatalf("decapsulated request = %x, err=%v", plain, err)
	}
	previousReader := cryptorand.Reader
	cryptorand.Reader = bytes.NewReader(decode("c789e7151fcba46158ca84b04464910d"))
	t.Cleanup(func() { cryptorand.Reader = previousReader })
	response, err := responseContext.Encapsulate(decode("0140c8"))
	if err != nil {
		t.Fatal(err)
	}
	wantResponse := decode("c789e7151fcba46158ca84b04464910d86f9013e404feea014e7be4a441f234f857fbd")
	if !bytes.Equal(response, wantResponse) {
		t.Fatalf("encapsulated response = %x, want %x", response, wantResponse)
	}
}
