package chainnet

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A per-network value read anywhere but the table. The scan covers every
// non-test .go file under internal/ and cmd/ (third_party/ is vendored code
// and is not scanned); comments are not code and are not scanned.
//
// It also applies the address rules (scan_address_rules_test.go): the
// network flag of a go-sdk address constructor must be the table's
// MainnetAddresses(), and go-sdk helpers that build a mainnet address on
// their own are refused.
//
// The limits of a literal scan (docs/operator/network.md): it does not see the
// "main" and "test" labels, a literal split across an expression, numeric
// constants such as a version byte or compact bits (0x6f, 0x1d00ffff),
// dot-imports, or any file outside internal/ and cmd/.
//
// networkLiterals are substrings no string literal may hold outside the
// allow-list: the provider bases, P2P seeds, default topics, network labels
// and the genesis and checkpoint hashes of either network.
var networkLiterals = []string{
	"/v1/bsv/main", "/v1/bsv/test", "arc.gorillapool.io", "broadcast.bsvblockchain.tech",
	"api.bitails.io", "test-api.bitails.io", "bananablocks.com/api", "arc-test.taal.com",
	"seed.bitcoinsv.io", "seed.satoshisvision.network", "testnet-seed.bitcoinsv.io",
	"anvil:mainnet", "anvil:testnet", "bsv-mainnet", "bsv-testnet",
	"000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
	"000000000933ea01ad0ee984209779baaec3ced90fa3f408719526f8d77f4943",
	"00000000000000000410f3a9b647da18f6421063b9a9a0c34889037d7fddee8f",
	"4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b",
}

// networkNumbers are chain heights no integer literal may be outside the
// table: the DAA heights and the mainnet checkpoint height.
var networkNumbers = []string{"504031", "504_031", "1188697", "1_188_697", "976000", "976_000"}

// networkSelectors are package-qualified identifiers, by import path, that
// name one network's value.
var networkSelectors = map[string][]string{
	"github.com/libsv/go-p2p/wire":                                   {"MainNet", "TestNet3", "TestNet"},
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag": {"MainNetActivationHeights", "TestNetActivationHeights"},
	"github.com/bsv-blockchain/go-sdk/overlay/lookup":                {"DEFAULT_SLAP_TRACKERS", "DEFAULT_TESTNET_SLAP_TRACKERS"},
	"github.com/bsv-blockchain/go-sdk/overlay":                       {"NetworkMainnet", "NetworkTestnet"},
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs":           {"NetworkMainnet", "NetworkTestnet"},
}

// networkScanAllowed lists the only files that may hold a per-network
// value, each with its reason. A stale entry fails the test.
var networkScanAllowed = map[string]string{
	"internal/chainnet/tables.go": "the per-network table itself",
}

func TestNoNetworkValueOutsideTheTable(t *testing.T) {
	root := filepath.Join("..", "..")
	hits := map[string][]string{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			for _, found := range scanNetworkValues(t, path) {
				hits[rel] = append(hits[rel], found)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for file, reason := range networkScanAllowed {
		if reason == "" {
			t.Errorf("allow-list entry %s has no reason", file)
		}
		if len(hits[file]) == 0 {
			t.Errorf("stale allow-list entry %s", file)
		}
		delete(hits, file)
	}
	files := make([]string, 0, len(hits))
	for file := range hits {
		files = append(files, file)
	}
	sort.Strings(files)
	for _, file := range files {
		t.Errorf("%s reads a per-network value outside internal/chainnet: %s", file, strings.Join(hits[file], ", "))
	}
}

func scanNetworkValues(t *testing.T, path string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	imports := map[string]string{} // local name -> import path
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		name := importPath[strings.LastIndex(importPath, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		imports[name] = importPath
	}
	rules := newAddressRules(file, imports)
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			if hit := rules.callHit(n); hit != "" {
				found = append(found, hit)
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				value, _ := strconv.Unquote(n.Value)
				for _, literal := range networkLiterals {
					if strings.Contains(value, literal) {
						found = append(found, strconv.Quote(literal))
					}
				}
			}
			if n.Kind == token.INT {
				for _, number := range networkNumbers {
					if n.Value == number {
						found = append(found, number)
					}
				}
			}
		case *ast.SelectorExpr:
			if hit := rules.selectorHit(n); hit != "" {
				found = append(found, hit)
			}
			if x, ok := n.X.(*ast.Ident); ok {
				for _, sel := range networkSelectors[imports[x.Name]] {
					if n.Sel.Name == sel {
						found = append(found, x.Name+"."+sel)
					}
				}
			}
		}
		return true
	})
	return found
}
