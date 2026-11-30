package content

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// A transaction in the tx folder is in scope on its own. Its file is read
// and verified when new or changed, and again once a verification is
// folderStampMaxAge old; a file that no longer hashes to its txid admits
// nothing.
func TestScopedFolderAdmission(t *testing.T) {
	_, _, c := gateTxs(t)
	txid := realTxid(c)
	dir := t.TempDir()
	writeTxFolderFile(t, dir, txid, c)
	path := filepath.Join(dir, txid+".tx")
	n := newGateNode(t) // no other source has it
	n.s.SetTxFolder(txsource.NewFolderSource(dir, 1<<20, nil))
	n.s.SetServePolicy(ServeScoped, &gateIndex{})
	now := time.Now()
	n.s.policy.Load().folder.now = func() time.Time { return now }

	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusOK || rec.Body.String() != "c" {
		t.Fatalf("folder tx: %d %q", rec.Code, rec.Body.String())
	}
	if rec := n.get("/content/" + realTxid([]byte("elsewhere")) + "_0"); rec.Code != http.StatusNotFound {
		t.Fatalf("a txid with no file: %d", rec.Code)
	}

	// Other bytes of another size: re-verified at once, and refused.
	if err := os.WriteFile(path, append([]byte{0x00}, c...), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusNotFound || rec.Body.String() != notInscribed("0") {
		t.Fatalf("changed file: %d %q", rec.Code, rec.Body.String())
	}
	writeTxFolderFile(t, dir, txid, c)
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusOK {
		t.Fatalf("restored file: %d", rec.Code)
	}

	// Other bytes of the same size and time are trusted only until the last
	// verification is folderStampMaxAge old.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	forged := append([]byte(nil), c...)
	forged[len(forged)-1] ^= 0xff
	if err := os.WriteFile(path, forged, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusOK || rec.Body.String() != "c" {
		t.Fatalf("within the stamp: %d %q (the bytes served are the verified ones)", rec.Code, rec.Body.String())
	}
	now = now.Add(folderStampMaxAge)
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusNotFound {
		t.Fatalf("after the stamp: %d", rec.Code)
	}

	// Removed: refused, and forgotten.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusNotFound {
		t.Fatalf("removed file: %d", rec.Code)
	}
	if a := n.s.policy.Load().folder; len(a.stamps) != 0 {
		t.Fatalf("stamps kept: %v", a.stamps)
	}
}

// A request for a txid with no file adds no stamp, so requests can never
// grow the admitter; stamps of files that verified stop at folderStampCap.
func TestFolderStampsAreBounded(t *testing.T) {
	dir := t.TempDir()
	a := newFolderAdmitter(txsource.NewFolderSource(dir, 1<<20, nil))
	for i := 0; i < 100; i++ {
		if a.admits(realTxid([]byte{byte(i)})) {
			t.Fatal("admitted a txid with no file")
		}
	}
	if len(a.stamps) != 0 {
		t.Fatalf("%d stamps for txids with no file", len(a.stamps))
	}
	for i := 0; i < folderStampCap+10; i++ {
		raw := []byte{byte(i), byte(i >> 8), 0xaa}
		writeTxFolderFile(t, dir, realTxid(raw), raw)
		if !a.admits(realTxid(raw)) {
			t.Fatalf("file %d not admitted", i)
		}
	}
	if len(a.stamps) != folderStampCap {
		t.Fatalf("%d stamps, want the cap %d", len(a.stamps), folderStampCap)
	}
	if newFolderAdmitter(nil).admits(realTxid([]byte{1})) {
		t.Fatal("no folder admitted a txid")
	}
}

// A failed folder check creates no stamp. Consequently a transaction written
// afterwards is admitted on the immediately following scoped request.
func TestScopedFolderAdmissionSeesWriterAfterMiss(t *testing.T) {
	_, _, raw := gateTxs(t)
	txid := realTxid(raw)
	dir := t.TempDir()
	n := newGateNode(t)
	n.s.SetTxFolder(txsource.NewFolderSource(dir, 1<<20, nil))
	n.s.SetServePolicy(ServeScoped, &gateIndex{})
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusNotFound {
		t.Fatalf("initial miss: %d", rec.Code)
	}
	if stamps := n.s.policy.Load().folder.stamps; len(stamps) != 0 {
		t.Fatalf("miss cached as stamps: %v", stamps)
	}
	w := txsource.NewFolderWriter(dir, 1<<20, 0)
	result, err := w.Put(txid, raw)
	if err != nil || result.Status != txsource.StatusWritten {
		t.Fatalf("writer Put = %#v, %v", result, err)
	}
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusOK || rec.Body.String() != "c" {
		t.Fatalf("written folder file: %d %q", rec.Code, rec.Body.String())
	}
}
