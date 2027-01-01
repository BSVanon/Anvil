package lookups_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

type gaspReaderSite struct {
	file, function, reader string
}

// Calls in the pinned SDK are reached through the audited engine entry points.
// Each repository reference is counted so another call in the same function
// also needs review. Method values and expressions are included.
var reviewedGASPReaders = map[gaspReaderSite]int{
	{"internal/overlay/declared/operations/reindex_source.go", "Next", "FindTopicOutputsPage"}:                    1,
	{"internal/overlay/storage/member_listing.go", "FindMemberUTXOsForTopic", "ScanMemberUTXOsForTopic"}:          1,
	{"internal/overlay/v3engine/detached.go", "FindUTXOsForTopic", "FindUTXOsForTopic"}:                           1,
	{"internal/overlay/v3engine/detached_optional.go", "FindMemberUTXOsForTopic", "FindMemberUTXOsForTopic"}:      1,
	{"internal/overlay/v3engine/detached_optional.go", "ScanMemberUTXOsForTopic", "ScanMemberUTXOsForTopic"}:      1,
	{"internal/overlay/v3engine/gasp_serving.go", "publicGASPPage", "ProvideForeignSyncResponse"}:                 1,
	{"internal/overlay/v3engine/handlers_gasp.go", "requestForeignGASPNode", "ProvideForeignGASPNode"}:            1,
	{"internal/overlay/v3engine/handlers_member_sync.go", "memberRequestSyncResponse", "FindMemberUTXOsForTopic"}: 1,
	{"internal/overlay/v3engine/handlers_member_sync.go", "memberRequestSyncResponse", "ScanMemberUTXOsForTopic"}: 1,
}

func TestIdentityGASPReaderSourceScan(t *testing.T) {
	require.NoError(t, scanGASPReaders(os.DirFS("../../.."), reviewedGASPReaders))
}

func TestIdentityGASPReaderSourceScanRejectsNewCaller(t *testing.T) {
	tree := fstest.MapFS{
		"internal/bypass.go": {Data: []byte(`package internal
func newReader(engine any) {
	engine.ProvideForeignGASPNode(nil, nil, nil, "tm_identity")
}`)},
	}
	err := scanGASPReaders(tree, nil)
	require.ErrorContains(t, err, "internal/bypass.go:3:")
	require.ErrorContains(t, err, "newReader references ProvideForeignGASPNode")
}

func scanGASPReaders(tree fs.FS, reviewed map[gaspReaderSite]int) error {
	remaining := maps.Clone(reviewed)
	fset := token.NewFileSet()
	err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != "." && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" ||
			entry.Name() == "vendor" || entry.Name() == "node_modules") {
			return fs.SkipDir
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := fs.ReadFile(tree, path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(fset, path, raw, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			var owner string
			if fn, ok := decl.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			var unreviewed *ast.SelectorExpr
			ast.Inspect(decl, func(node ast.Node) bool {
				if unreviewed != nil {
					return false
				}
				sel, ok := node.(*ast.SelectorExpr)
				if ok && isGASPReader(sel.Sel.Name) {
					key := gaspReaderSite{path, owner, sel.Sel.Name}
					if remaining[key] == 0 {
						unreviewed = sel
						return false
					}
					remaining[key]--
				}
				return true
			})
			if unreviewed != nil {
				return fmt.Errorf("%s: %s references %s without reader review", fset.Position(unreviewed.Pos()), owner, unreviewed.Sel.Name)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for site, count := range remaining {
		if count != 0 {
			return fmt.Errorf("%s: stale reader review for %s.%s", site.file, site.function, site.reader)
		}
	}
	return nil
}

func isGASPReader(name string) bool {
	switch name {
	case "FindUTXOsForTopic", "FindTopicOutputsPage", "FindMemberUTXOsForTopic", "ScanMemberUTXOsForTopic":
		return true
	}
	return strings.HasPrefix(name, "ProvideForeign")
}
