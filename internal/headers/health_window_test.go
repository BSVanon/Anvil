package headers

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/libsv/go-p2p/wire"
)

const logStoreDamaged = "header store damaged"

// putStored replaces the stored header bytes at height h, as damage would.
func putStored(t *testing.T, s *Store, h uint32, raw []byte) {
	t.Helper()
	if err := s.db.Put(heightToKey(prefixHeader, h), raw, nil); err != nil {
		t.Fatal(err)
	}
}

func headerBytes(t *testing.T, hdr *wire.BlockHeader) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := hdr.Serialize(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// failReadAt makes reads of the stored header at height h fail on every
// attempt, as a persistent database read error would.
func failReadAt(s *Store, h uint32) {
	s.failHeaderRead = func(height uint32) error {
		if height == h {
			return errors.New("injected read error")
		}
		return nil
	}
}

// publicDamageText is the fixed /status text of each kind of damage.
var publicDamageText = map[string]string{
	damageMissing:     "no header stored at this height",
	damageUnreadable:  "storage read error (see the node log)",
	damageUndecodable: "stored header cannot be decoded",
	damageUnlinked:    "stored header is not the block the header above it links to",
}

func wantDamage(t *testing.T, s *Store, height uint32, kind string) {
	t.Helper()
	d := s.RulesStatus().Damage
	if d == nil || d.Height != height || d.Kind != kind || d.Error != publicDamageText[kind] || d.At == "" {
		t.Fatalf("damage %+v, want height %d kind %s error %q", d, height, kind, publicDamageText[kind])
	}
}

// TestDamagedWindowHeaderDoesNotWedgeSync is probe B of the review: the stored
// header 50 blocks below the tip is replaced by a copy claiming bits
// 0x03000001, an enormous amount of work. A window that counted it would put
// every real block below the difficulty floor, and sync would stop for good.
// The window stops at the header that does not link, so the real chain syncs
// on, and the damage is reported and logged once.
func TestDamagedWindowHeaderDoesNotWedgeSync(t *testing.T) {
	c := loadRealChain(t)
	bad := *c.at(976450)
	bad.Bits = 0x03000001
	sum := new(big.Int)
	for h := uint32(976501 - floorWindow); h <= 976500; h++ {
		hdr := c.at(h)
		if h == 976450 {
			hdr = &bad
		}
		sum.Add(sum, WorkForHeader(hdr))
	}
	if new(big.Int).Mul(WorkForHeader(c.at(976501)), big.NewInt(floorWindow*floorDivisor)).Cmp(sum) >= 0 {
		t.Fatal("counted, the damaged header does not lift the floor above the real block 976501, so this probe tests nothing")
	}
	damaged := func(t *testing.T) *Store {
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
		putStored(t, s, 976450, headerBytes(t, &bad))
		return s
	}

	t.Run("AddHeaders", func(t *testing.T) {
		logs := captureLog(t)
		s := damaged(t)
		for h := uint32(976501); h <= 976502; h++ {
			if err := s.AddHeaders(h, c.span(h, h)); err != nil {
				t.Fatalf("the real block %d: %v", h, err)
			}
		}
		assertRealHash(t, s, c, 976501, 976502)
		wantDamage(t, s, 976450, damageUnlinked)
		if got := strings.Count(logs.String(), logStoreDamaged); got != 1 {
			t.Fatalf("the damage was logged %d times over two batches, want once:\n%s", got, logs)
		}
	})

	t.Run("P2P sync", func(t *testing.T) {
		s := damaged(t)
		peer := &mockPeer{batches: [][]*wire.BlockHeader{c.span(976501, 976700)}}
		tip, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(peer)
		if err != nil || tip != 976700 {
			t.Fatalf("tip %d, err %v, want the real chain to 976700", tip, err)
		}
		assertRealHash(t, s, c, 976700)
	})

	t.Run("HTTP fallback sync", func(t *testing.T) {
		s := damaged(t)
		srv := serveSparse(t, map[uint32]*wire.BlockHeader{976500: c.at(976500), 976501: c.at(976501)})
		tip, err := NewSyncer(s, wire.MainNet, testLogger()).SyncFromHTTPPeer(srv.URL)
		if err != nil || tip != 976501 {
			t.Fatalf("tip %d, err %v, want the real block 976501", tip, err)
		}
		assertRealHash(t, s, c, 976501)
	})
}

// TestWindowDamageKinds: a missing, unreadable, undecodable or unlinked
// stored header in the window never stops the real chain, and /status names
// the height and the kind.
func TestWindowDamageKinds(t *testing.T) {
	c := loadRealChain(t)
	readErr, fileName := readErrorNamingAFile(t)
	for _, tc := range []struct {
		kind   string
		class  string
		damage func(t *testing.T, s *Store)
	}{
		{damageMissing, "other", func(t *testing.T, s *Store) {
			if err := s.db.Delete(heightToKey(prefixHeader, 976450), nil); err != nil {
				t.Fatal(err)
			}
		}},
		{damageUnreadable, "not_found", func(t *testing.T, s *Store) {
			s.failHeaderRead = func(h uint32) error {
				if h == 976450 {
					return readErr
				}
				return nil
			}
		}},
		{damageUndecodable, "other", func(t *testing.T, s *Store) { putStored(t, s, 976450, make([]byte, 79)) }},
		{damageUnlinked, "other", func(t *testing.T, s *Store) { putStored(t, s, 976450, headerBytes(t, c.at(976449))) }},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			logs := captureLog(t)
			s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
			tc.damage(t, s)
			if err := s.AddHeaders(976501, c.span(976501, 976501)); err != nil {
				t.Fatalf("the real block 976501: %v", err)
			}
			wantDamage(t, s, 976450, tc.kind)
			out := logs.String()
			if !strings.Contains(out, "height=976450 kind="+tc.kind+" error_class="+tc.class) || strings.Contains(out, fileName) {
				t.Fatalf("want damage height, kind and fixed class without storage detail:\n%s", out)
			}
		})
	}
}

// TestWindowReadErrorDoesNotWedgeSync: a stored header in the window that the
// database fails to read on every attempt no longer fails every batch. The
// real chain is stored on both write paths, and the error is reported and
// logged once.
func TestWindowReadErrorDoesNotWedgeSync(t *testing.T) {
	c := loadRealChain(t)

	t.Run("AddHeaders", func(t *testing.T) {
		logs := captureLog(t)
		s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
		failReadAt(s, 976470)
		for h := uint32(976501); h <= 976503; h++ {
			if err := s.AddHeaders(h, c.span(h, h)); err != nil {
				t.Fatalf("the real block %d: %v", h, err)
			}
		}
		assertRealHash(t, s, c, 976503)
		wantDamage(t, s, 976470, damageUnreadable)
		if got := strings.Count(logs.String(), logStoreDamaged); got != 1 {
			t.Fatalf("the read error was logged %d times over three batches, want once:\n%s", got, logs)
		}
	})

	t.Run("P2P sync, reorg path", func(t *testing.T) {
		// The store's top 20 blocks are a stale branch; the peer sends the
		// real chain from the fork point at 976480, so the window is read
		// below the fork point, through the failing height.
		stale := relinked(c.at(976480).BlockHash(), c.span(976481, 976500), 0x01)
		seed := append(append([]*wire.BlockHeader{}, c.span(c.first, 976480)...), stale...)
		s := openSeededStore(t, productionStore, c.first, seed)
		failReadAt(s, 976470)
		peer := &mockPeer{batches: [][]*wire.BlockHeader{c.span(976481, 976510)}}
		tip, err := NewSyncer(s, wire.MainNet, testLogger()).SyncWith(peer)
		if err != nil || tip != 976510 {
			t.Fatalf("tip %d, err %v, want the reorg to the real chain at 976510", tip, err)
		}
		assertRealHash(t, s, c, 976481, 976510)
		wantDamage(t, s, 976470, damageUnreadable)
	})
}

// TestWindowDamageBoundary: the floor for 976501 reads the 144 headers
// 976357 to 976500. Damage at 976356 leaves all of them in the window, so the
// floor still rejects the forged header. Damage at 976357 leaves 143, so the
// floor is skipped for it: the window fails open, and the damage is reported.
func TestWindowDamageBoundary(t *testing.T) {
	c := loadRealChain(t)
	forged := []*wire.BlockHeader{forgedHeader(t)}

	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	putStored(t, s, 976356, make([]byte, 79))
	wantFloorRejection(t, s.AddHeaders(976501, forged))
	assertTipUnchanged(t, s, c, 976500)
	wantDamage(t, s, 976356, damageUndecodable)

	s = openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	putStored(t, s, 976357, make([]byte, 79))
	if err := s.AddHeaders(976501, forged); err != nil {
		t.Fatalf("with 143 verified headers below it the floor is skipped: %v", err)
	}
	wantDamage(t, s, 976357, damageUndecodable)
}

// TestIntactWindowStillEnforces: with every stored header in the window
// intact the floor rejects the forged header as before, the real block is
// then stored, and nothing is reported or logged as damage.
func TestIntactWindowStillEnforces(t *testing.T) {
	c := loadRealChain(t)
	logs := captureLog(t)
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976500))
	wantFloorRejection(t, s.AddHeaders(976501, []*wire.BlockHeader{forgedHeader(t)}))
	assertTipUnchanged(t, s, c, 976500)
	if err := s.AddHeaders(976501, c.span(976501, 976501)); err != nil {
		t.Fatalf("the real block 976501: %v", err)
	}
	if st := s.RulesStatus(); st.Mode != "enforce" || st.Damage != nil || st.Violations != 0 || st.LastViolation != nil {
		t.Fatalf("rules status %+v, want enforce with no damage or violation", st)
	}
	if out := logs.String(); strings.Contains(out, "level=ERROR") {
		t.Fatalf("an intact store logged an error:\n%s", out)
	}
}
