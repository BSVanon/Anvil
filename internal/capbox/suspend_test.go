package capbox

import (
	"errors"
	"strings"
	"testing"
)

func TestSuspendBoxBlocksSendsAndKeepsMessages(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{})
	if err := h.send(view.ID, secret, "before"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SuspendBox(view.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.send(view.ID, secret, "during"); err != ErrRefused {
		t.Fatalf("suspended send: %v", err)
	}
	if m, _, _ := h.sink.Usage(Sender(view.ID), owner); m != 1 {
		t.Fatalf("stored messages after suspend = %d", m)
	}
	list, _ := h.store.List(owner)
	if len(list) != 1 || !list[0].Suspended {
		t.Fatalf("owner view = %+v", list)
	}
	admin, err := h.store.AdminList()
	if err != nil || len(admin.Boxes) != 1 || !admin.Boxes[0].Suspended || admin.Boxes[0].Owner != owner {
		t.Fatalf("admin list = %+v, %v", admin, err)
	}
	if err := h.store.ResumeBox(view.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.send(view.ID, secret, "after"); err != nil {
		t.Fatalf("resumed send: %v", err)
	}
	if err := h.store.SuspendBox(strings.Repeat("ef", IDBytes)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("suspend unknown box: %v", err)
	}
	if err := h.store.SuspendBox("bad"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("suspend malformed box: %v", err)
	}
}

func TestSuspendOwnerBlocksEveryBoxAndCreate(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	a, aSecret := h.create(t, owner, QueueOptions{})
	b, bSecret := h.create(t, owner, QueueOptions{})
	bystander := testOwner(t)
	c, cSecret := h.create(t, bystander, QueueOptions{})
	if err := h.store.SuspendOwner(owner); err != nil {
		t.Fatal(err)
	}
	for _, box := range [][2]string{{a.ID, aSecret}, {b.ID, bSecret}} {
		if err := h.send(box[0], box[1], "x"); err != ErrRefused {
			t.Fatalf("suspended owner's box: %v", err)
		}
	}
	if err := h.send(c.ID, cSecret, "x"); err != nil {
		t.Fatalf("bystander: %v", err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{}); !errors.Is(err, ErrOwnerSuspended) {
		t.Fatalf("create while suspended: %v", err)
	}
	admin, err := h.store.AdminList()
	if err != nil || len(admin.SuspendedOwners) != 1 || admin.SuspendedOwners[0] != owner || len(admin.Boxes) != 3 {
		t.Fatalf("admin list = %+v, %v", admin, err)
	}
	for _, box := range admin.Boxes {
		if box.OwnerSuspended != (box.Owner == owner) {
			t.Fatalf("box %+v owner_suspended wrong", box)
		}
	}
	if err := h.store.ResumeOwner(owner); err != nil {
		t.Fatal(err)
	}
	if err := h.send(a.ID, aSecret, "x"); err != nil {
		t.Fatalf("after resume: %v", err)
	}
	if err := h.store.SuspendOwner("not-a-key"); !errors.Is(err, ErrInvalidOwner) {
		t.Fatalf("invalid owner: %v", err)
	}
	// An owner with no boxes yet can be suspended ahead of time.
	if err := h.store.SuspendOwner(testOwner(t)); err != nil {
		t.Fatal(err)
	}
}

func TestAdminListEmptyIsNonNil(t *testing.T) {
	h := newHarness(t, Options{})
	admin, err := h.store.AdminList()
	if err != nil || admin.Boxes == nil || admin.SuspendedOwners == nil {
		t.Fatalf("admin list = %#v, %v", admin, err)
	}
}
