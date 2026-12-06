package addrcheck

import (
	"bytes"
	"encoding/hex"
	"errors"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
	"github.com/bsv-blockchain/go-sdk/script"
)

func TestParseP2PKHAddress(t *testing.T) {
	address, err := ParseP2PKHAddress("1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hex.EncodeToString(address.PublicKeyHash), "62e907b15cbf27d5425399ebf6f0fb50ebb88f18"; got != want {
		t.Fatalf("hash=%s, want %s", got, want)
	}
	if _, err := ParseP2PKHAddress("mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn"); err != nil {
		t.Fatalf("valid testnet address: %v", err)
	}
}

func TestParseMainnetP2PKHAddress(t *testing.T) {
	if _, err := ParseMainnetP2PKHAddress("1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"); err != nil {
		t.Fatalf("valid mainnet address: %v", err)
	}
	if _, err := ParseMainnetP2PKHAddress("mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn"); !errors.Is(err, ErrNotMainnet) {
		t.Fatalf("testnet error=%v, want ErrNotMainnet", err)
	}
}

func TestParseP2PKHAddressRejectsInvalidInput(t *testing.T) {
	for _, value := range []string{
		"1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNb",
		"1B1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa",
		"3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy",
		base58.Encode(bytes.Repeat([]byte{1}, 24)),
		base58.Encode(bytes.Repeat([]byte{1}, 26)),
		"0",
	} {
		if _, err := ParseP2PKHAddress(value); err == nil {
			t.Fatalf("accepted invalid address %q", value)
		}
	}
}

func TestParseP2PKHAddressPreservesSDKError(t *testing.T) {
	_, want := script.NewAddressFromString("0")
	_, got := ParseP2PKHAddress("0")
	if got == nil {
		t.Fatal("accepted malformed address")
	}
	if got.Error() != want.Error() {
		t.Fatalf("error=%q, want SDK error %q", got, want)
	}
}

func TestOnlyAddrcheckParsesAddressStrings(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test file")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Skip what the go tool skips: names starting with "." or "_", and
		// testdata. Nested worktrees and tool folders are not module code.
		if entry.IsDir() && path != root {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// Only files the go tool builds here: a file behind a build tag
		// such as a local probe tool is not product code.
		if match, err := build.Default.MatchFile(filepath.Dir(path), entry.Name()); err != nil || !match {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		if usesSDKAddressParser(file) && filepath.Clean(path) != filepath.Join(root, "internal/addrcheck/addrcheck.go") {
			return &unexpectedAddressParser{path: path}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSDKAddressParserScanDetectsAliasMethodValue(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "alias.go", `package test
import s "github.com/bsv-blockchain/go-sdk/script"
var parseAddress = s.NewAddressFromString
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !usesSDKAddressParser(file) {
		t.Fatal("alias method value bypassed address parser scan")
	}
}

func usesSDKAddressParser(file *ast.File) bool {
	aliases := make(map[string]struct{})
	dotImport := false
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != "github.com/bsv-blockchain/go-sdk/script" {
			continue
		}
		if spec.Name == nil {
			aliases["script"] = struct{}{}
			continue
		}
		if spec.Name.Name == "." {
			dotImport = true
		} else if spec.Name.Name != "_" {
			aliases[spec.Name.Name] = struct{}{}
		}
	}
	if len(aliases) == 0 && !dotImport {
		return false
	}

	selectorNames := make(map[*ast.Ident]struct{})
	found := false
	ast.Inspect(file, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		selectorNames[selector.Sel] = struct{}{}
		ident, ok := selector.X.(*ast.Ident)
		if !ok || selector.Sel.Name != "NewAddressFromString" {
			return true
		}
		if _, ok := aliases[ident.Name]; ok {
			found = true
		}
		return true
	})
	if found || !dotImport {
		return found
	}
	ast.Inspect(file, func(node ast.Node) bool {
		ident, ok := node.(*ast.Ident)
		if !ok || ident.Name != "NewAddressFromString" || ident.Obj != nil {
			return true
		}
		_, isSelectorName := selectorNames[ident]
		if !isSelectorName {
			found = true
		}
		return !found
	})
	return found
}

type unexpectedAddressParser struct{ path string }

func (e *unexpectedAddressParser) Error() string {
	return "direct address parser reference outside addrcheck: " + e.path
}
