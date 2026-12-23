package gossip

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestPublicSurfacesCannotUseUnfilteredPeerViews(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(current), "..", ".."))
	violations, err := scanUnfilteredPeerViews(root, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) > 0 {
		t.Fatalf("unfiltered peer view reached production code:\n%s", strings.Join(violations, "\n"))
	}
}

func TestPublicPeerViewGuardRejectsExactBypasses(t *testing.T) {
	tests := []struct {
		name, filename, source string
	}{
		{name: "call", filename: "public.go", source: `package fixture
type Manager struct{}
	func (*Manager) OperatorPeerList() []string { return nil }
	func public(manager *Manager) { _ = manager.OperatorPeerList() }
`},
		{name: "method_value", filename: "public.go", source: `package fixture
type Manager struct{}
func (*Manager) OperatorPeerList() []string { return nil }
func public(manager *Manager) { _ = manager.OperatorPeerList }
`},
		{name: "closure_in_admin", filename: "internal/api/admin_node.go", source: `package fixture
type Manager struct{}
func (*Manager) OperatorPeerList() []string { return nil }
func handleAdminNode(manager *Manager) { _ = func() []string { return manager.OperatorPeerList() } }
`},
		{name: "package_initializer", filename: "public.go", source: `package fixture
type Manager struct{}
func (*Manager) OperatorPeerList() []string { return nil }
var raw = (*Manager).OperatorPeerList
`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			violations := fixturePeerViewViolations(t, test.filename, test.source)
			if len(violations) != 1 {
				t.Fatalf("guard violations = %v, want one", violations)
			}
		})
	}
}

func TestPublicPeerViewGuardAllowsOnlyDirectDoctorPeerCount(t *testing.T) {
	const header = `package fixture
type Manager struct{}
func (*Manager) PeerCount() int { return 0 }
func (*Manager) OperatorPeerList() []string { return nil }
type Other struct{}
func (*Other) PeerCount() int { return 0 }
type Server struct{ manager *Manager }
`
	tests := []struct {
		name, filename, body string
		want                 int
	}{
		{"direct_doctor_count", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorLocalResults() { _ = s.manager.PeerCount() }`, 0},
		{"doctor_closure", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorLocalResults() { _ = func() int { return s.manager.PeerCount() } }`, 1},
		{"doctor_method_value", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorLocalResults() { _ = s.manager.PeerCount }`, 1},
		{"doctor_other_function", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorOther() { _ = s.manager.PeerCount() }`, 1},
		{"doctor_peer_list", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorLocalResults() { _ = s.manager.OperatorPeerList() }`, 1},
		{"other_file", "internal/api/status.go", `func (s *Server) adminDoctorLocalResults() { _ = s.manager.PeerCount() }`, 1},
		{"other_receiver", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorLocalResults() { var o *Other; _ = o.PeerCount() }`, 1},
		{"shadowed_receiver", "internal/api/admin_doctor.go", `func (s *Server) adminDoctorLocalResults() { { s := &Other{}; _ = s.PeerCount() } }`, 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			violations := fixturePeerViewViolations(t, test.filename, header+test.body+"\n")
			if len(violations) != test.want {
				t.Fatalf("guard violations = %v, want %d", violations, test.want)
			}
		})
	}
}

// DialedPeers is a peer view without the unlisted and class filters: it is
// reachable only from the node's own naming decision.
func TestPublicPeerViewGuardAllowsDialedPeersOnlyInNamedMeshIdentities(t *testing.T) {
	const header = `package fixture
type Manager struct{}
func (*Manager) DialedPeers() []string { return nil }
`
	tests := []struct {
		name, filename, body string
		want                 int
	}{
		{"naming_closure", "cmd/anvil/named_mesh_peers.go", `func namedMeshIdentities(m *Manager) func() []string { return func() []string { return m.DialedPeers() } }`, 0},
		{"other_function", "cmd/anvil/named_mesh_peers.go", `func other(m *Manager) []string { return m.DialedPeers() }`, 1},
		{"other_file", "internal/api/status.go", `func namedMeshIdentities(m *Manager) []string { return m.DialedPeers() }`, 1},
		{"method_value", "cmd/anvil/named_mesh_peers.go", `func namedMeshIdentities(m *Manager) { _ = m.DialedPeers }`, 1},
		{"package_initializer", "public.go", `var raw = (*Manager).DialedPeers`, 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			violations := fixturePeerViewViolations(t, test.filename, header+test.body+"\n")
			if len(violations) != test.want {
				t.Fatalf("guard violations = %v, want %d", violations, test.want)
			}
		})
	}
}

func TestPublicPeerViewGuardAllowsSharedOperatorViewCall(t *testing.T) {
	const source = `package operatorview
type Manager struct{}
func (*Manager) OperatorPeerList() []string { return nil }
func FromManager(manager *Manager) []string { return manager.OperatorPeerList() }
`
	if violations := fixturePeerViewViolations(t, "internal/operatorview/topology.go", source); len(violations) != 0 {
		t.Fatalf("operator view violations = %v, want none", violations)
	}
}

func fixturePeerViewViolations(t *testing.T, filename, source string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Selections: make(map[*ast.SelectorExpr]*types.Selection)}
	if _, err := new(types.Config).Check("github.com/BSVanon/Anvil/internal/gossip", fset, []*ast.File{file}, info); err != nil {
		t.Fatal(err)
	}
	return peerViewViolationsInFile(fset, file, info)
}

func scanUnfilteredPeerViews(root string, patterns ...string) ([]string, error) {
	fset := token.NewFileSet()
	loaded, err := packages.Load(&packages.Config{
		Dir: root, Fset: fset, Tests: false, Env: append(os.Environ(), "GOWORK=off"),
		BuildFlags: []string{"-tags=nobdk"},
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
	}, patterns...)
	if err != nil {
		return nil, err
	}
	var violations []string
	for _, pkg := range loaded {
		if len(pkg.Errors) > 0 {
			return nil, fmt.Errorf("load %s: %s", pkg.PkgPath, pkg.Errors[0])
		}
		for _, file := range pkg.Syntax {
			violations = append(violations, peerViewViolationsInFile(fset, file, pkg.TypesInfo)...)
		}
	}
	sort.Strings(violations)
	return violations, nil
}

func peerViewViolationsInFile(fset *token.FileSet, file *ast.File, info *types.Info) []string {
	var violations []string
	parents := make(map[ast.Node]ast.Node)
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			return true
		}
		for _, child := range nodeChildren(node) {
			parents[child] = node
		}
		return true
	})
	ast.Inspect(file, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if isOperatorViewFromManager(info, selector) {
			if allowedDirectCall(fset, selector, parents, "internal/api/admin_node.go", "handleAdminNode") {
				return true
			}
			violations = append(violations, fset.Position(selector.Pos()).String()+" uses operatorview.FromManager")
			return true
		}
		if selector.Sel.Name != "PeerList" && selector.Sel.Name != "PeerCount" && selector.Sel.Name != "OperatorPeerList" && selector.Sel.Name != "DialedPeers" {
			return true
		}
		if selector.Sel.Name == "PeerCount" && isConnectionEventPeerCount(info, selector) {
			return true
		}
		// The operator-only doctor route reports the live peer count, a bare
		// integer with no identities. Only a direct call there is allowed.
		if selector.Sel.Name == "PeerCount" && isGossipManagerPeerCount(info, selector) &&
			allowedDirectCall(fset, selector, parents, "internal/api/admin_doctor.go", "adminDoctorLocalResults") {
			return true
		}
		if selector.Sel.Name == "OperatorPeerList" && allowedOperatorPeerList(fset, selector, parents) {
			return true
		}
		// DialedPeers lists identities and endpoints without the unlisted or
		// class filters. The node's own naming decision is its one reader.
		if selector.Sel.Name == "DialedPeers" && allowedDialedPeers(fset, selector, parents) {
			return true
		}
		violations = append(violations, fset.Position(selector.Pos()).String()+" uses "+selector.Sel.Name)
		return true
	})
	return violations
}

func nodeChildren(node ast.Node) []ast.Node {
	var children []ast.Node
	ast.Inspect(node, func(child ast.Node) bool {
		if child == nil || child == node {
			return true
		}
		children = append(children, child)
		return false
	})
	return children
}

func allowedOperatorPeerList(fset *token.FileSet, selector *ast.SelectorExpr, parents map[ast.Node]ast.Node) bool {
	return allowedDirectCall(fset, selector, parents, "internal/operatorview/topology.go", "FromManager")
}

// allowedDialedPeers allows one direct call of DialedPeers: the closure
// namedMeshIdentities returns (its identities feed a set the node compares
// against, and are never answered to anyone).
func allowedDialedPeers(fset *token.FileSet, selector *ast.SelectorExpr, parents map[ast.Node]ast.Node) bool {
	call, ok := parents[selector].(*ast.CallExpr)
	if !ok || call.Fun != selector {
		return false
	}
	filename := filepath.ToSlash(fset.Position(selector.Pos()).Filename)
	if !strings.HasSuffix(filename, "/cmd/anvil/named_mesh_peers.go") && filename != "cmd/anvil/named_mesh_peers.go" {
		return false
	}
	for node := parents[selector]; node != nil; node = parents[node] {
		if decl, ok := node.(*ast.FuncDecl); ok {
			return decl.Name.Name == "namedMeshIdentities"
		}
	}
	return false
}

func allowedDirectCall(fset *token.FileSet, selector *ast.SelectorExpr, parents map[ast.Node]ast.Node, fileSuffix, function string) bool {
	call, ok := parents[selector].(*ast.CallExpr)
	if !ok || call.Fun != selector {
		return false
	}
	filename := filepath.ToSlash(fset.Position(selector.Pos()).Filename)
	if !strings.HasSuffix(filename, "/"+fileSuffix) && filename != fileSuffix {
		return false
	}
	for node := parents[selector]; node != nil; node = parents[node] {
		switch typed := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.FuncDecl:
			return typed.Name.Name == function
		}
	}
	return false
}

func isOperatorViewFromManager(info *types.Info, selector *ast.SelectorExpr) bool {
	if selector.Sel.Name != "FromManager" {
		return false
	}
	function, ok := info.Uses[selector.Sel].(*types.Func)
	return ok && function.Pkg() != nil && function.Pkg().Path() == "github.com/BSVanon/Anvil/internal/operatorview"
}

// isGossipManagerPeerCount reports whether the selector resolves to the
// method declared as gossip.(*Manager).PeerCount, so another type's PeerCount
// can't use the doctor allowance.
func isGossipManagerPeerCount(info *types.Info, selector *ast.SelectorExpr) bool {
	selection := info.Selections[selector]
	if selection == nil || selection.Kind() != types.MethodVal {
		return false
	}
	method, ok := selection.Obj().(*types.Func)
	if !ok || method.Name() != "PeerCount" {
		return false
	}
	signature, ok := method.Type().(*types.Signature)
	if !ok || signature.Recv() == nil {
		return false
	}
	receiver := types.Unalias(signature.Recv().Type())
	if pointer, ok := receiver.(*types.Pointer); ok {
		receiver = types.Unalias(pointer.Elem())
	}
	named, ok := receiver.(*types.Named)
	return ok && named.Obj().Name() == "Manager" && named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == "github.com/BSVanon/Anvil/internal/gossip"
}

func isConnectionEventPeerCount(info *types.Info, selector *ast.SelectorExpr) bool {
	selection := info.Selections[selector]
	if selection == nil {
		return false
	}
	field, ok := selection.Obj().(*types.Var)
	if !ok || !field.IsField() || field.Name() != "PeerCount" {
		return false
	}
	receiver := types.Unalias(selection.Recv())
	if pointer, ok := receiver.(*types.Pointer); ok {
		receiver = types.Unalias(pointer.Elem())
	}
	named, ok := receiver.(*types.Named)
	return ok && named.Obj().Name() == "ConnectionEvent" && named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == "github.com/BSVanon/Anvil/internal/gossip"
}
