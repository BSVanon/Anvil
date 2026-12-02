package operations

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
)

func TestAddListRemove(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "topics")
	data := []byte(`{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`)
	if _, _, err := Add(data, dir, []string{"tm_uhrp", "ls_uhrp"}); err != nil {
		t.Fatal(err)
	}
	state := List(dir, nil)
	if len(state.Loaded) != 1 || state.Loaded[0].Manager != "tm_neutral" {
		t.Fatalf("list = %+v", state)
	}
	if err := Remove("tm_neutral", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tm_neutral.json")); !os.IsNotExist(err) {
		t.Fatalf("declaration remains: %v", err)
	}
	if _, _, err := Check(data, dir, []string{"tm_neutral"}); err == nil {
		t.Fatal("reserved manager was accepted")
	} else if refusal, ok := err.(*RefusalError); !ok || refusal.Code != string(declared.CodeReservedName) {
		t.Fatalf("reserved error = %v", err)
	}
}

func TestAddUsesDataDirectoryOwnershipForCreatedPaths(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "topics")
	info, err := os.Stat(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	var calls []struct {
		path     string
		uid, gid int
	}
	previous := chownDeclarationPath
	chownDeclarationPath = func(path string, uid, gid int) error {
		calls = append(calls, struct {
			path     string
			uid, gid int
		}{path, uid, gid})
		return nil
	}
	t.Cleanup(func() { chownDeclarationPath = previous })
	data := neutralDeclaration("remove")
	if _, _, err := Add(data, dir, nil); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		path     string
		uid, gid int
	}{{dir, int(stat.Uid), int(stat.Gid)}, {filepath.Join(dir, "tm_neutral.json"), int(stat.Uid), int(stat.Gid)}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("chown calls = %+v, want %+v", calls, want)
	}
	for path, mode := range map[string]os.FileMode{dir: 0o750, filepath.Join(dir, "tm_neutral.json"): 0o640} {
		got, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got.Mode().Perm() != mode {
			t.Fatalf("%s mode = %v; want %v", path, got.Mode().Perm(), mode)
		}
	}
}

func TestAddIsIdempotentAndReplacesRefusedFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	data := neutralDeclaration("remove")
	_, fingerprint, err := Add(data, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, again, err := Add(data, dir, nil); err != nil || again != fingerprint {
		t.Fatalf("idempotent add = %q, %v; want %q", again, err, fingerprint)
	}
	changed := []byte(string(data) + "\n")
	if _, _, err := Add(changed, dir, nil); err == nil {
		t.Fatal("different installed bytes were accepted")
	} else {
		var refusal *RefusalError
		if !errors.As(err, &refusal) || refusal.Code != string(declared.CodeDuplicateName) || refusal.Message != "manager or service name is already installed; remove it first" {
			t.Fatalf("duplicate refusal = %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tm_neutral.json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Add(data, dir, nil); err != nil {
		t.Fatalf("valid declaration did not replace refused file: %v", err)
	}
}

func TestListMissingDirectoryUsesJSONArrays(t *testing.T) {
	state := List(filepath.Join(t.TempDir(), "missing"), nil)
	if state.Loaded == nil || state.Refused == nil {
		t.Fatalf("missing directory state has nil arrays: %+v", state)
	}
}

func TestCheckAndAddRejectDirectoryWideRefusal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4097; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("entry-%04d", i)), nil, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	for name, check := range map[string]func() error{
		"check": func() error { _, _, err := Check(neutralDeclaration("remove"), dir, nil); return err },
		"add":   func() error { _, _, err := Add(neutralDeclaration("remove"), dir, nil); return err },
	} {
		err := check()
		refusal, ok := err.(*RefusalError)
		if !ok || refusal.Code != string(declared.CodeTooManyEntries) || refusal.Message != "declaration directory contains too many entries" {
			t.Fatalf("%s refusal = %v", name, err)
		}
	}
}

func TestCheckAndAddAccountForDuplicateRefusedClaims(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []string{"tm_alpha", "tm_beta"} {
		if err := os.WriteFile(filepath.Join(dir, manager+".json"), namedDeclaration(manager, "ls_shared"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	for name, check := range map[string]func() error{
		"check": func() error { _, _, err := Check(namedDeclaration("tm_gamma", "ls_shared"), dir, nil); return err },
		"add":   func() error { _, _, err := Add(namedDeclaration("tm_gamma", "ls_shared"), dir, nil); return err },
	} {
		err := check()
		refusal, ok := err.(*RefusalError)
		if !ok || refusal.Code != string(declared.CodeDuplicateName) {
			t.Fatalf("%s duplicate refusal = %v", name, err)
		}
	}
	if _, _, err := Add(namedDeclaration("tm_alpha", "ls_alpha"), dir, nil); err != nil {
		t.Fatalf("replacement that removes duplicate collision failed: %v", err)
	}
	state := List(dir, nil)
	if len(state.Loaded) != 2 || len(state.Refused) != 0 {
		t.Fatalf("replacement state = %+v", state)
	}
}

func neutralDeclaration(spent string) []byte {
	return []byte(`{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"` + spent + `"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`)
}

func namedDeclaration(manager, service string) []byte {
	data := string(neutralDeclaration("remove"))
	data = strings.ReplaceAll(data, "tm_neutral", manager)
	return []byte(strings.ReplaceAll(data, "ls_neutral", service))
}
