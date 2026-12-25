package chainnet

import (
	"go/ast"
	"strings"
)

// The address rules of the source scan (TestNoNetworkValueOutsideTheTable).
// go-sdk builds a P2PKH address in one of two network forms, and several of
// its helpers pick the mainnet form themselves. In production code:
//
//   - a function in addressFlagFuncs takes the network as its second
//     argument, and that argument must be a call of the table's helper,
//     X.MainnetAddresses() (chainnet.Active().MainnetAddresses() or
//     chainnet.For(n).MainnetAddresses()): a literal, a constant, a
//     variable or any expression around one is refused. A call through a
//     variable the same file binds to such a function is checked the same way;
//   - a function in mainnetOnlyFuncs builds a mainnet address with no network
//     argument, and any reference to it is refused;
//   - a zero-argument call of a method in mainnetOnlyMethods
//     ((*script.Script).Address and Addresses, which build the mainnet form)
//     is refused in a file that imports a go-sdk package. The scan has no
//     type information, so it refuses any zero-argument call of those names
//     there; a file that needs one on another type must rename it.
//
// Not seen: such a function passed as a value to another function, a variable
// bound in another file, or a method value (s.Address without the call).

// addressFlagFuncs are, by import path, the go-sdk functions whose second
// argument is the mainnet flag.
var addressFlagFuncs = map[string][]string{
	sdkScriptPackage: {
		"NewAddressFromPublicKey", "NewAddressFromPublicKeyHash",
		"NewAddressFromPublicKeyString", "NewAddressFromPublicKeyWithCompression",
	},
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh": {"Decode"},
}

// mainnetOnlyFuncs are, by import path, go-sdk functions that build a mainnet
// address with no network argument (go-sdk v1.7.10 compat/bip32/hd_key.go).
var mainnetOnlyFuncs = map[string][]string{
	"github.com/bsv-blockchain/go-sdk/compat/bip32": {"GetAddressFromHDKey", "GetAddressStringFromHDKey", "GetAddressesForPath"},
}

// mainnetOnlyMethods are go-sdk methods that build a mainnet address and take
// no network (go-sdk v1.7.10 script/script.go, (*Script).Address and
// (*Script).Addresses).
var mainnetOnlyMethods = []string{"Address", "Addresses"}

const (
	sdkModule        = "github.com/bsv-blockchain/go-sdk/"
	sdkScriptPackage = sdkModule + "script"
)

// addressRules applies the rules above to one file.
type addressRules struct {
	imports map[string]string // local name -> import path
	aliases map[string]string // variable -> the addressFlagFuncs function it is bound to
	sdk     bool              // the file imports a go-sdk package
}

func newAddressRules(file *ast.File, imports map[string]string) *addressRules {
	r := &addressRules{imports: imports, aliases: map[string]string{}}
	for _, path := range imports {
		r.sdk = r.sdk || strings.HasPrefix(path, sdkModule)
	}
	bind := func(name *ast.Ident, value ast.Expr) {
		if fn := r.flagFunc(value); fn != "" {
			r.aliases[name.Name] = fn
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.ValueSpec:
			for i, value := range n.Values {
				if i < len(n.Names) {
					bind(n.Names[i], value)
				}
			}
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, value := range n.Rhs {
					if ident, ok := n.Lhs[i].(*ast.Ident); ok {
						bind(ident, value)
					}
				}
			}
		}
		return true
	})
	return r
}

// qualified returns "pkg.Name" when expr is a selector on an imported package
// whose path is in table and whose name is listed there.
func (r *addressRules) qualified(expr ast.Expr, table map[string][]string) string {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	x, ok := selector.X.(*ast.Ident)
	if !ok {
		return ""
	}
	for _, name := range table[r.imports[x.Name]] {
		if selector.Sel.Name == name {
			return x.Name + "." + name
		}
	}
	return ""
}

func (r *addressRules) flagFunc(expr ast.Expr) string { return r.qualified(expr, addressFlagFuncs) }

// callHit reports a broken rule at call, or "".
func (r *addressRules) callHit(call *ast.CallExpr) string {
	fn := r.flagFunc(call.Fun)
	if ident, ok := call.Fun.(*ast.Ident); ok && fn == "" && r.aliases[ident.Name] != "" {
		fn = ident.Name + " (" + r.aliases[ident.Name] + ")"
	}
	if fn != "" {
		if len(call.Args) < 2 || !isTableFlag(call.Args[1]) {
			return "address network flag not from the table at " + fn
		}
		return ""
	}
	if selector, ok := call.Fun.(*ast.SelectorExpr); ok && r.sdk && len(call.Args) == 0 {
		for _, name := range mainnetOnlyMethods {
			if selector.Sel.Name == name {
				return "mainnet-only address method ." + name + "()"
			}
		}
	}
	return ""
}

// selectorHit reports a reference to a mainnetOnlyFuncs function, or "".
func (r *addressRules) selectorHit(selector *ast.SelectorExpr) string {
	if fn := r.qualified(selector, mainnetOnlyFuncs); fn != "" {
		return "mainnet-only address function " + fn
	}
	return ""
}

// isTableFlag reports whether expr is a call of the table's helper:
// X.MainnetAddresses() with no arguments.
func isTableFlag(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "MainnetAddresses"
}
