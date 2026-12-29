package logaddr

import (
	"go/ast"
	"go/types"
	"strings"
)

func (s *scanner) paymentField(e *ast.SelectorExpr, inherited flow) flow {
	path, name, _ := namedType(s.pkg.TypesInfo.TypeOf(e.X))
	if !strings.HasSuffix(path, "/internal/api") {
		return inherited
	}
	switch name {
	case "brc121Payment":
		switch e.Sel.Name {
		case "price", "generation":
			return inherited.keep(allTaint &^ payment)
		default:
			return inherited.join(flow{0: payment})
		}
	case "brc121Entry":
		switch e.Sel.Name {
		case "TxID", "Vout", "Nonce", "Time", "Sender", "SenderCiphertext", "Satoshis", "BEEF", "Binding":
			return inherited.join(flow{0: payment})
		default:
			return inherited.keep(allTaint &^ payment)
		}
	}
	return inherited
}

// Results from the payment parsers include submitted headers, decoded
// transactions and errors that may carry input details.
func paymentSource(fn *types.Func) taint {
	if !strings.HasSuffix(methodPath(fn), "/internal/api") {
		return 0
	}
	switch fn.Name() {
	case "readBRC121Headers", "parseBRC121Headers", "parseBRC121BEEF", "parseBRC121BEEFWith":
		return payment
	case "due", "lookup":
		if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
			if _, name, _ := namedType(recv.Type()); name == "brc121Journal" {
				return payment
			}
		}
	}
	return 0
}

// The guard ordinarily allows numeric diagnostics such as counts. Numbers
// sourced from the payment itself, such as vout and sats, are private.
func flowMask(t types.Type) taint {
	if carriesText(t) {
		return allTaint
	}
	var mask taint
	if t != nil {
		if scalar, ok := t.Underlying().(*types.Basic); ok && scalar.Info()&types.IsNumeric != 0 {
			mask = payment
		}
	}
	if privateDiagnosticType(t) {
		mask |= privateDiagnostic
	}
	return mask
}
