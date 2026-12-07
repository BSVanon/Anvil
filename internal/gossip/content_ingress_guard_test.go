package gossip

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

const anvilModule = "github.com/BSVanon/Anvil"

type guardSymbol struct {
	pkg, receiver, name string
}

var protectedIngressSources = []guardSymbol{
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "handlePeerMessage"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "handleMessage"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onData"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onDataAfterClassRate"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onTopics"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onDataRequest"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onDataResponse"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onDataResponseAfterClassRate"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onSHIPSync"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onSlashWarning"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onMsgForward"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onACMEChallenge"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onHomeClaim"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onHomeRevoke"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onHomeAck"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onHomeStatus"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onTxResponse"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onTxAnnounce"},
	{pkg: anvilModule + "/internal/gossip", receiver: "Manager", name: "onTxRequest"},
	{pkg: anvilModule + "/internal/overlay/storage", receiver: "Storage", name: "InsertOutputs"},
	{pkg: anvilModule + "/cmd/anvil", name: "runNamedPeerGASPSyncWithTimeout"},
	{pkg: anvilModule + "/cmd/anvil", name: "syncNamedPeersOnce"},
	{pkg: anvilModule + "/cmd/anvil", name: "syncNamedPeer"},
	{pkg: anvilModule + "/cmd/anvil", name: "syncCanonicalGASPPages"},
	{pkg: anvilModule + "/cmd/anvil", name: "syncMemberGASPPages"},
	{pkg: anvilModule + "/cmd/anvil", receiver: "oversizeSkippingRemote", name: "GetInitialResponse"},
	{pkg: anvilModule + "/cmd/anvil", receiver: "oversizeSkippingRemote", name: "RequestNode"},
	{pkg: anvilModule + "/cmd/anvil", receiver: "memberCursorRemote", name: "GetInitialResponse"},
	{pkg: anvilModule + "/cmd/anvil", receiver: "unavailableSkippingRemote", name: "GetInitialResponse"},
	{pkg: anvilModule + "/cmd/anvil", receiver: "unavailableSkippingRemote", name: "RequestNode"},
	{pkg: anvilModule + "/internal/api", receiver: "Server", name: "registerMemberGASPRoutes"},
	{pkg: anvilModule + "/internal/overlay/v3engine", receiver: "Handlers", name: "memberRequestSyncResponse"},
	{pkg: anvilModule + "/internal/overlay/v3engine", receiver: "Handlers", name: "MemberRequestForeignGASPNode"},
}

var publicContentSinks = []guardSymbol{
	{pkg: anvilModule + "/internal/txsource", receiver: "FolderWriter", name: "Put"},
	{pkg: anvilModule + "/internal/txsource", receiver: "FolderWriter", name: "PutBatch"},
	{pkg: anvilModule + "/internal/content", receiver: "Server", name: "storeInscription"},
	{pkg: anvilModule + "/internal/content", name: "NewServer"},
	{pkg: anvilModule + "/internal/content", receiver: "Server", name: "SetTxFolder"},
	{pkg: anvilModule + "/internal/content", receiver: "Server", name: "SetProviders"},
	{pkg: anvilModule + "/internal/spv", receiver: "ProofFetcher", name: "SetTxFolder"},
	{pkg: anvilModule + "/internal/spv", receiver: "ProofFetcher", name: "SetProviders"},
}

// TestProtectedIngressCannotReachPublicContentSinks builds SSA for every
// production package, including cmd/anvil wiring. VTA refines a sound CHA
// graph and follows interface dispatch and function values conservatively.
// Its sources are the named ingress entries plus every Anvil method that
// library code calls back into (callbackSources).
func TestProtectedIngressCannotReachPublicContentSinks(t *testing.T) {
	graph, functions, program := loadIngressProgram(t)
	sources := resolveGuardSymbols(t, functions, protectedIngressSources)
	sources = append(sources, callbackSources(t, program, functions)...)
	sinks := resolveGuardSymbols(t, functions, publicContentSinks)
	sinkSet := make(map[*ssa.Function]bool, len(sinks))
	for _, sink := range sinks {
		sinkSet[sink] = true
	}
	for _, source := range sources {
		if path := callPathToSink(graph, source, sinkSet); path != nil {
			t.Errorf("protected ingress reaches a public content sink:\n%s", formatCallPath(path))
		}
	}
}

func loadIngressProgram(t *testing.T) (*callgraph.Graph, map[*ssa.Function]bool, *ssa.Program) {
	t.Helper()
	_, current, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(current), "..", ".."))
	config := &packages.Config{
		Mode:       packages.LoadAllSyntax,
		Dir:        root,
		Tests:      false,
		BuildFlags: []string{"-tags=nobdk"},
		Env:        append(os.Environ(), "GOWORK=off"),
	}
	loaded, err := packages.Load(config, "./...")
	if err != nil {
		t.Fatalf("load module for ingress call graph: %v", err)
	}
	if count := packages.PrintErrors(loaded); count != 0 {
		t.Fatalf("load module for ingress call graph: %d package errors", count)
	}
	program, _ := ssautil.AllPackages(loaded, ssa.InstantiateGenerics)
	program.Build()
	functions := ssautil.AllFunctions(program)
	for function := range functions {
		functions[function] = isAnvilFunction(function)
	}
	return vta.CallGraph(functions, cha.CallGraph(program)), functions, program
}

func isAnvilFunction(function *ssa.Function) bool {
	if function.Pkg != nil && function.Pkg.Pkg != nil {
		return strings.HasPrefix(function.Pkg.Pkg.Path(), anvilModule+"/")
	}
	object := function.Object()
	return object != nil && object.Pkg() != nil && strings.HasPrefix(object.Pkg().Path(), anvilModule+"/")
}

func resolveGuardSymbols(t *testing.T, functions map[*ssa.Function]bool, symbols []guardSymbol) []*ssa.Function {
	t.Helper()
	resolved := make([]*ssa.Function, 0, len(symbols))
	for _, symbol := range symbols {
		var matches []*ssa.Function
		for function, included := range functions {
			if included && function.Synthetic == "" && matchesGuardSymbol(function, symbol) {
				matches = append(matches, function)
			}
		}
		if len(matches) != 1 {
			var names []string
			for _, match := range matches {
				names = append(names, match.String())
			}
			sort.Strings(names)
			t.Fatalf("resolve call-graph symbol %+v: got %d matches %v", symbol, len(matches), names)
		}
		resolved = append(resolved, matches[0])
	}
	return resolved
}

func matchesGuardSymbol(function *ssa.Function, symbol guardSymbol) bool {
	object := function.Object()
	if object == nil || object.Pkg() == nil || object.Pkg().Path() != symbol.pkg || object.Name() != symbol.name {
		return false
	}
	signature, ok := object.Type().(*types.Signature)
	if !ok {
		return false
	}
	if symbol.receiver == "" {
		return signature.Recv() == nil
	}
	if signature.Recv() == nil {
		return false
	}
	receiver := types.TypeString(signature.Recv().Type(), func(*types.Package) string { return "" })
	return strings.TrimLeft(receiver, "*") == symbol.receiver
}

func callPathToSink(graph *callgraph.Graph, source *ssa.Function, sinks map[*ssa.Function]bool) []*callgraph.Edge {
	start := graph.Nodes[source]
	if start == nil {
		return nil
	}
	seen := map[*callgraph.Node]bool{start: true}
	queue := []*callgraph.Node{start}
	previous := make(map[*callgraph.Node]*callgraph.Edge)
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		for _, edge := range node.Out {
			if edge.Callee == nil || edge.Callee.Func == nil || seen[edge.Callee] {
				continue
			}
			seen[edge.Callee] = true
			previous[edge.Callee] = edge
			if sinks[edge.Callee.Func] {
				return rebuildCallPath(start, edge.Callee, previous)
			}
			queue = append(queue, edge.Callee)
		}
	}
	return nil
}

func rebuildCallPath(start, end *callgraph.Node, previous map[*callgraph.Node]*callgraph.Edge) []*callgraph.Edge {
	var reversed []*callgraph.Edge
	for current := end; current != start; {
		edge := previous[current]
		reversed = append(reversed, edge)
		current = edge.Caller
	}
	path := make([]*callgraph.Edge, len(reversed))
	for i := range reversed {
		path[len(reversed)-1-i] = reversed[i]
	}
	return path
}

func formatCallPath(path []*callgraph.Edge) string {
	lines := make([]string, 0, len(path)+1)
	if len(path) > 0 {
		lines = append(lines, "  "+path[0].Caller.Func.String())
	}
	for _, edge := range path {
		position := "synthetic"
		if edge.Site != nil {
			position = edge.Site.Parent().Prog.Fset.Position(edge.Site.Pos()).String()
		}
		lines = append(lines, fmt.Sprintf("    -> %s (%s)", edge.Callee.Func.String(), position))
	}
	return strings.Join(lines, "\n")
}
