package logaddr

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"
)

// Peer addresses can come from configuration, learned records or a stored
// connection. Match the declaring type and field so unrelated URLs and labels
// with similar names do not become address sources.
func (s *scanner) peerAddressField(e *ast.SelectorExpr) bool {
	return slices.Contains(s.peerAddressFields(s.pkg.TypesInfo.TypeOf(e.X)), e.Sel.Name)
}

func (s *scanner) peerAddressFields(t types.Type) []string {
	if s.graph.localOnly {
		return nil
	}
	path, name, _ := namedType(t)
	switch {
	case strings.HasSuffix(path, "/internal/gossip"):
		switch name {
		case "MeshPeer", "PeerInfo":
			return []string{"Endpoint"}
		case "peerCandidate":
			return []string{"URL"}
		case "peerExchangeState":
			return []string{"advertURL"}
		case "PeerAdvertiseConfig":
			return []string{"ExplicitURL"}
		}
	case strings.HasSuffix(path, "/internal/p2p"):
		switch name {
		case "Peer", "MempoolMonitor":
			return []string{"addr"}
		case "BlockTxFetcher", "TxFetcher":
			return []string{"addresses"}
		}
	case strings.HasSuffix(path, "/internal/doctor"):
		if name == "Inputs" {
			return []string{"MeshSeeds", "BSVNodes"}
		}
	case strings.HasSuffix(path, "/internal/config"):
		switch name {
		case "MeshConfig", "DeprecatedMeshConfig":
			return []string{"Seeds", "AdvertiseURL"}
		case "PeersConfig", "PeerRoster":
			return []string{"Seeds"}
		case "BSVConfig":
			return []string{"Nodes", "HeaderFallbackPeers"}
		}
	}
	return nil
}

// Peer fields are sourced when they are read. Their taint does not become
// a source for an unrelated field of the same record.
func (s *scanner) compositeFlow(e *ast.CompositeLit) flow {
	var f flow
	t := s.pkg.TypesInfo.TypeOf(e)
	addressFields := s.peerAddressFields(t)
	var record *types.Struct
	if t != nil {
		record, _ = t.Underlying().(*types.Struct)
	}
	for i, el := range e.Elts {
		var name string
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok {
				name = key.Name
			}
			if record == nil {
				f = f.join(s.expr(kv.Key))
			}
			el = kv.Value
		} else if len(addressFields) > 0 && record != nil {
			name = record.Field(i).Name()
		}
		value := s.expr(el)
		if slices.Contains(addressFields, name) {
			value = value.keep(allTaint &^ peerAddr)
		}
		f = f.join(value)
	}
	return f
}

// Inspect the argument as written. A typed record includes its address
// fields, while a projection from it follows the usual field rules.
func (s *scanner) isPeerRecord(arg ast.Expr) bool {
	return len(s.peerAddressFields(s.pkg.TypesInfo.TypeOf(arg))) > 0
}

// Formatting, boxing and structured-log attributes preserve a whole record.
func (s *scanner) wrapsPeerRecord(call *ast.CallExpr, fn *types.Func) bool {
	if tv := s.pkg.TypesInfo.Types[call.Fun]; !tv.IsType() {
		switch methodPath(fn) {
		case "log/slog":
			switch fn.Name() {
			case "Any", "Group", "GroupAttrs":
			default:
				return false
			}
		case "fmt":
			switch fn.Name() {
			case "Sprint", "Sprintf", "Sprintln", "Errorf":
			default:
				return false
			}
		default:
			return false
		}
	}
	return slices.ContainsFunc(call.Args, s.isPeerRecord)
}

// An authenticated session's identity is established by its key. The
// transport's dial address does not flow into the session's key field.
func (s *scanner) peerFieldInput(e *ast.SelectorExpr, inherited flow) flow {
	if e.Sel.Name == "PeerIdentityKey" {
		path, name, _ := namedType(s.pkg.TypesInfo.TypeOf(e.X))
		if path == "github.com/bsv-blockchain/go-sdk/auth" && name == "PeerSession" {
			return inherited.keep(allTaint &^ peerAddr)
		}
	}
	return inherited
}

// The authenticated gossip message callback crosses a dependency boundary.
// Its payload is frame text even if the SDK has already unwrapped it.
func (s *scanner) peerDecode(c *ast.CallExpr, fn *types.Func) bool {
	if !strings.HasSuffix(s.pkg.PkgPath, "/internal/gossip") || fn == nil {
		return false
	}
	switch methodPath(fn) {
	case "golang.org/x/net/websocket":
		if fn.Name() == "Receive" && len(c.Args) == 2 {
			return s.mark(c.Args[1], flow{0: request})
		}
	case "github.com/bsv-blockchain/go-sdk/auth":
		if fn.Name() != "ListenForGeneralMessages" || len(c.Args) != 1 {
			return false
		}
		if callback, ok := ast.Unparen(c.Args[0]).(*ast.FuncLit); ok && len(callback.Type.Params.List) == 3 {
			payload := callback.Type.Params.List[2].Names
			if len(payload) == 1 {
				return s.mark(payload[0], flow{0: request})
			}
		}
	}
	return false
}

// wire.ReadMessage returns a decoded message, its payload and a decode error.
// ReadMessageN adds a byte count, which carriesText already excludes.
func peerReadSource(fn *types.Func) taint {
	if methodPath(fn) == "github.com/libsv/go-p2p/wire" {
		switch fn.Name() {
		case "ReadMessage", "ReadMessageN":
			return request
		}
	}
	return 0
}

// Production binds this test seam to the concrete block download method
// at construction. Follow it so a bootstrap hash reaches the P2P scan.
func (g *callGraph) blockDownloadTarget(selection *types.Selection) *functionSummary {
	path, name, _ := namedType(selection.Recv())
	if !strings.HasSuffix(path, "/internal/p2p") || name != "BlockTxFetcher" || selection.Obj().Name() != "fetchBlockFn" {
		return nil
	}
	method, _, _ := types.LookupFieldOrMethod(selection.Recv(), true, selection.Obj().Pkg(), "downloadBlock")
	if fn, ok := method.(*types.Func); ok {
		return g.functions[fn.Origin()]
	}
	return nil
}
