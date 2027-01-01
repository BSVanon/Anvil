package lookups

import (
	"errors"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var errIdentitySnapshotTest = errors.New("injected identity snapshot read failure")

type identityFaultSnapshot struct {
	identitySnapshot
	failKey   string
	failAfter int
}

func (s identityFaultSnapshot) Get(key []byte, ro *opt.ReadOptions) ([]byte, error) {
	if s.failKey == string(key) {
		return nil, errIdentitySnapshotTest
	}
	return s.identitySnapshot.Get(key, ro)
}

func (s identityFaultSnapshot) NewIterator(scan *util.Range, ro *opt.ReadOptions) iterator.Iterator {
	iter := s.identitySnapshot.NewIterator(scan, ro)
	if s.failAfter < 0 {
		return iter
	}
	return &identityFaultIterator{Iterator: iter, left: s.failAfter}
}

type identityFaultIterator struct {
	iterator.Iterator
	left  int
	fault bool
}

func (i *identityFaultIterator) Next() bool {
	if i.left == 0 {
		i.fault = true
		return false
	}
	i.left--
	return i.Iterator.Next()
}

func (i *identityFaultIterator) Error() error {
	if i.fault {
		return errIdentitySnapshotTest
	}
	return i.Iterator.Error()
}

func (f IdentityServeFixture) FailSnapshotRead(t *testing.T, key string) {
	t.Helper()
	failIdentitySnapshot(t, f.Service, key, -1)
}

func failIdentitySnapshot(t *testing.T, s *IdentityLookupService, key string, after int) {
	t.Helper()
	open := s.snapshot
	t.Cleanup(func() { s.snapshot = open })
	s.snapshot = func() (identitySnapshot, error) {
		view, err := open()
		if err != nil {
			return nil, err
		}
		return identityFaultSnapshot{identitySnapshot: view, failKey: key, failAfter: after}, nil
	}
}

func (f IdentityServeFixture) FailSnapshotScan(t *testing.T, after int) {
	t.Helper()
	failIdentitySnapshot(t, f.Service, "", after)
}

type identityScanObserver struct {
	identitySnapshot
	onScan func(string)
}

func (s identityScanObserver) NewIterator(scan *util.Range, ro *opt.ReadOptions) iterator.Iterator {
	s.onScan(string(scan.Start))
	return s.identitySnapshot.NewIterator(scan, ro)
}

func (f IdentityServeFixture) ObserveSnapshotScans(t *testing.T, onScan func(string)) {
	t.Helper()
	open := f.Service.snapshot
	t.Cleanup(func() { f.Service.snapshot = open })
	f.Service.snapshot = func() (identitySnapshot, error) {
		view, err := open()
		return identityScanObserver{view, onScan}, err
	}
}
