package declared

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func writeFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func refusalByFile(refused []Refused, file string) (Refused, bool) {
	for _, item := range refused {
		if item.File == file {
			return item, true
		}
	}
	return Refused{}, false
}

func TestLoadDirDuplicateRefusesBoth(t *testing.T) {
	dir := t.TempDir()
	files := []string{"duplicate_name_a.json", "duplicate_name_b.json"}
	for _, file := range files {
		data := readFixture(t, "invalid", file)
		var declaration Declaration
		if err := decodeStrict(data, &declaration); err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, declaration.Manager+".json", data)
	}
	loaded, refused := LoadDir(dir, nil)
	if len(loaded) != 0 || len(refused) != 2 {
		t.Fatalf("loaded=%d refused=%d, want 0/2", len(loaded), len(refused))
	}
	for _, item := range refused {
		if item.Code != CodeDuplicateName {
			t.Fatalf("%s code = %s, want duplicate_name", item.File, item.Code)
		}
	}
}

func TestLoadDirNameRefusals(t *testing.T) {
	tests := []struct {
		name     string
		fixture  string
		file     string
		reserved []string
		code     Code
	}{
		{"reserved", "reserved_name.json", "tm_test_reserved.json", []string{"tm_test_reserved"}, CodeReservedName},
		{"reserved_service", "reserved_name.json", "tm_test_reserved.json", []string{"ls_test_reserved"}, CodeReservedName},
		{"bad_name", "bad_name.json", "tm_test_1.json", nil, CodeBadName},
		{"mismatch", "name_mismatch.json", "tm_test_other.json", nil, CodeNameMismatch},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, test.file, readFixture(t, "invalid", test.fixture))
			loaded, refused := LoadDir(dir, test.reserved)
			if len(loaded) != 0 || len(refused) != 1 || refused[0].Code != test.code {
				t.Fatalf("loaded=%v refused=%v, want code %s", loaded, refused, test.code)
			}
		})
	}
}

func TestLoadDirUnsafeFilesDoNotBlock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	writeFile(t, dir, "target", []byte("target"))
	if err := os.Symlink(target, filepath.Join(dir, "tm_test_link.json")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "tm_test_pipe.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "tm_test_oversize.json", []byte(strings.Repeat("x", maxFileBytes+1)))
	_, refused := LoadDir(dir, nil)
	for _, file := range []string{"tm_test_link.json", "tm_test_pipe.json", "tm_test_oversize.json"} {
		item, found := refusalByFile(refused, file)
		if !found || item.Code != CodeUnsafeFile {
			t.Fatalf("%s refusal = %#v, found=%v", file, item, found)
		}
	}
}

func TestLoadDirSocket(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_socket.json"
	path := filepath.Join(dir, name)
	listener, err := net.Listen("unix", path)
	if err == nil {
		defer listener.Close()
	} else if nodeErr := unix.Mknod(path, uint32(unix.S_IFSOCK|0o600), 0); nodeErr != nil {
		t.Skipf("socket row unavailable in this sandbox: listen=%v mknod=%v", err, nodeErr)
	}
	_, refused := LoadDir(dir, nil)
	item, found := refusalByFile(refused, name)
	if !found || item.Code != CodeUnsafeFile {
		t.Fatalf("socket refusal = %#v, found=%v", item, found)
	}
}

func TestLoadDirDeviceOrRecordedSkip(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_device.json"
	path := filepath.Join(dir, name)
	if err := unix.Mknod(path, uint32(unix.S_IFCHR|0o600), 0); err != nil {
		t.Skipf("device row unavailable in this sandbox: %v", err)
	}
	_, refused := LoadDir(dir, nil)
	item, found := refusalByFile(refused, name)
	if !found || item.Code != CodeUnsafeFile {
		t.Fatalf("device refusal = %#v, found=%v", item, found)
	}
}

func TestLoadDirGrowthAfterFstatIsBounded(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_tagged.json"
	writeFile(t, dir, name, readFixture(t, "valid", name))
	loaded, refused := loadDir(dir, nil, loadHooks{afterFstat: func(path string) {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.Write([]byte(strings.Repeat("x", maxFileBytes))); err != nil {
			t.Fatal(err)
		}
	}})
	item, found := refusalByFile(refused, name)
	if len(loaded) != 0 || !found || item.Code != CodeUnsafeFile {
		t.Fatalf("loaded=%v refusal=%#v found=%v", loaded, item, found)
	}
}

func TestLoadDirFingerprintStableAndSensitive(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_tagged.json"
	data := readFixture(t, "valid", name)
	writeFile(t, dir, name, data)
	first, refused := LoadDir(dir, nil)
	second, _ := LoadDir(dir, nil)
	if len(refused) != 0 || len(first) != 1 || len(second) != 1 || first[0].Fingerprint != second[0].Fingerprint {
		t.Fatalf("unstable load: first=%v second=%v refused=%v", first, second, refused)
	}
	want := sha256.Sum256(data)
	if first[0].Fingerprint != hex.EncodeToString(want[:]) {
		t.Fatalf("fingerprint = %s, want %x", first[0].Fingerprint, want)
	}
	writeFile(t, dir, name, append(append([]byte(nil), data...), ' '))
	changed, refused := LoadDir(dir, nil)
	if len(refused) != 0 || len(changed) != 1 || changed[0].Fingerprint == first[0].Fingerprint {
		t.Fatalf("one-byte change did not change fingerprint: changed=%v refused=%v", changed, refused)
	}
}

func TestLoadDirMixedFilesLoadsEveryValidFile(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"tm_test_tagged.json", "tm_test_template.json"} {
		writeFile(t, dir, name, readFixture(t, "valid", name))
	}
	writeFile(t, dir, "tm_test_invalid.json", readFixture(t, "invalid", "invalid.json"))
	loaded, refused := LoadDir(dir, nil)
	if len(loaded) != 2 || len(refused) != 1 || refused[0].Code != CodeInvalid {
		t.Fatalf("loaded=%v refused=%v, want two valid and one invalid", loaded, refused)
	}
}

func TestLoadDirInvalidLookupHasSafeMessage(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_tagged.json"
	var declaration map[string]any
	if err := json.Unmarshal(readFixture(t, "valid", name), &declaration); err != nil {
		t.Fatal(err)
	}
	declaration["lookup"] = "not an object"
	data, err := json.Marshal(declaration)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, name, data)

	_, refused := LoadDir(dir, nil)
	item, found := refusalByFile(refused, name)
	if !found || item.Code != CodeInvalid || item.Location != "lookup" {
		t.Fatalf("refusal = %#v, found=%v", item, found)
	}
	for _, detail := range []string{"json:", "Go struct", "declared."} {
		if strings.Contains(item.Message, detail) {
			t.Fatalf("message = %q, contains decoder detail %q", item.Message, detail)
		}
	}
}

func TestLoadDirReadFailureHasConstantPathlessMessage(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_tagged.json"
	writeFile(t, dir, name, readFixture(t, "valid", name))

	_, refused := loadDir(dir, nil, loadHooks{read: func(io.Reader) ([]byte, error) {
		return nil, fmt.Errorf("read %s: simulated failure", filepath.Join(dir, name))
	}})
	item, found := refusalByFile(refused, name)
	if !found || item.Code != CodeUnsafeFile || item.Message != refusalUnsafeFile || strings.Contains(item.Message, dir) {
		t.Fatalf("refusal = %#v, found=%v", item, found)
	}
}

func TestLoadDirTooManyFiles(t *testing.T) {
	dir := t.TempDir()
	base := fixtureDeclaration(t, "tm_test_tagged.json")
	allNames := make([]string, 0, maxDeclarationFiles+2)
	for i := 0; i < maxDeclarationFiles+2; i++ {
		suffix := alphaSuffix(i)
		copy := *base
		copy.Manager = "tm_test_many_" + suffix
		copy.Service = "ls_test_many_" + suffix
		data, err := json.Marshal(&copy)
		if err != nil {
			t.Fatal(err)
		}
		name := copy.Manager + ".json"
		allNames = append(allNames, name)
		writeFile(t, dir, name, data)
	}
	sort.Strings(allNames)
	loaded, refused := LoadDir(dir, nil)
	if len(loaded) != maxDeclarationFiles || len(refused) != 1 || refused[0].Code != CodeTooManyFiles {
		t.Fatalf("loaded=%d refused=%v", len(loaded), refused)
	}
	for i, item := range loaded {
		if item.File != allNames[i] {
			t.Fatalf("loaded[%d]=%q, want lexical %q", i, item.File, allNames[i])
		}
	}
	if refused[0].File != allNames[maxDeclarationFiles] {
		t.Fatalf("too_many_files representative=%q, want %q", refused[0].File, allNames[maxDeclarationFiles])
	}
}

func alphaSuffix(value int) string {
	value++
	var out string
	for value > 0 {
		value--
		out = fmt.Sprintf("%c", 'a'+rune(value%26)) + out
		value /= 26
	}
	return out
}

func TestInvalidFixtureInventory(t *testing.T) {
	want := []string{
		"bad_name.json", "name_mismatch.json", "reserved_name.json",
		"duplicate_name_a.json", "duplicate_name_b.json", "invalid.json",
		"cap_exceeded.json", "unsafe_file.json", "unsupported_version.json",
		"too_many_files.json",
	}
	for _, name := range want {
		if _, err := os.Stat(filepath.Join("testdata", "invalid", name)); err != nil {
			t.Errorf("missing invalid fixture %s: %v", name, err)
		}
	}
}
