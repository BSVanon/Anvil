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

func TestListCopiesNestedCaptureLocationWithoutDirectoryPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	data := strings.Replace(string(neutralDeclaration("remove")), `"captures":{}`, `"captures":{"bad":{"from":{"literal":"x"},"type":"bogus"}}`, 1)
	if err := os.WriteFile(filepath.Join(dir, "tm_neutral.json"), []byte(data), 0o640); err != nil {
		t.Fatal(err)
	}
	state := List(dir, nil)
	if len(state.Refused) != 1 || state.Refused[0].Location != "admission.rules[0].captures[0].type" || strings.Contains(state.Refused[0].Location, dir) {
		t.Fatalf("refused state = %+v", state)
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

func TestCheckAndAddRejectSixtyFifthDeclaration(t *testing.T) {
	for _, candidate := range []struct {
		name    string
		manager string
		service string
	}{
		{name: "sorts last", manager: "tm_zzzz", service: "ls_zzzz"},
		{name: "sorts first", manager: "tm_aaaa", service: "ls_aaaa"},
	} {
		t.Run(candidate.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "topics")
			seedFullDeclarationDir(t, dir)
			data := namedDeclaration(candidate.manager, candidate.service)
			for name, check := range map[string]func() error{
				"check": func() error { _, _, err := Check(data, dir, nil); return err },
				"add":   func() error { _, _, err := Add(data, dir, nil); return err },
			} {
				err := check()
				refusal, ok := err.(*RefusalError)
				if !ok || refusal.Code != string(declared.CodeTooManyFiles) || refusal.Message != "declaration directory contains more than 64 entries" {
					t.Fatalf("%s refusal = %v", name, err)
				}
			}
		})
	}
}

func TestAddReplacesExistingEntryInFullDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	seedFullDeclarationDir(t, dir)
	manager, service := fullDeclarationNames(0)
	if err := os.WriteFile(filepath.Join(dir, manager+".json"), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Add(namedDeclaration(manager, service), dir, nil); err != nil {
		t.Fatalf("replacement in full directory failed: %v", err)
	}
	state := List(dir, nil)
	if len(state.Loaded) != 64 || len(state.Refused) != 0 {
		t.Fatalf("replacement state = %+v", state)
	}
}

func TestListAndCheckRejectUnsafeTopicsPath(t *testing.T) {
	for _, setup := range []struct {
		name string
		do   func(string) error
	}{
		{name: "regular file", do: func(path string) error { return os.WriteFile(path, nil, 0o640) }},
		{name: "dangling symlink", do: func(path string) error { return os.Symlink("missing", path) }},
	} {
		t.Run(setup.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "topics")
			if err := setup.do(dir); err != nil {
				t.Fatal(err)
			}
			state := List(dir, nil)
			if len(state.Loaded) != 0 || len(state.Refused) != 1 || state.Refused[0].Code != string(declared.CodeUnsafeFile) || state.Refused[0].Message != "declaration directory cannot be read" {
				t.Fatalf("list state = %+v", state)
			}
			_, _, err := Check(neutralDeclaration("remove"), dir, nil)
			refusal, ok := err.(*RefusalError)
			if !ok || refusal.Code != string(declared.CodeUnsafeFile) || refusal.Message != "declaration directory cannot be read" {
				t.Fatalf("check refusal = %v", err)
			}
		})
	}
}

func seedFullDeclarationDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		manager, service := fullDeclarationNames(i)
		if err := os.WriteFile(filepath.Join(dir, manager+".json"), namedDeclaration(manager, service), 0o640); err != nil {
			t.Fatal(err)
		}
	}
}

func fullDeclarationNames(index int) (string, string) {
	suffix := string([]byte{byte('a' + index/26), byte('a' + index%26)})
	return "tm_middle_" + suffix, "ls_middle_" + suffix
}

func neutralDeclaration(spent string) []byte {
	return []byte(`{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"` + spent + `"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`)
}

func namedDeclaration(manager, service string) []byte {
	data := string(neutralDeclaration("remove"))
	data = strings.ReplaceAll(data, "tm_neutral", manager)
	return []byte(strings.ReplaceAll(data, "ls_neutral", service))
}
