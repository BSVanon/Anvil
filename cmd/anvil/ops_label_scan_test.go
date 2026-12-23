package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// outputCall names the calls that write somewhere an operator or a peer can
// read: a logger method, fmt, log or slog, an error constructor.
var outputCall = regexp.MustCompile(`(?i)log|print|error|warn|info|debug|fatal|panic|msg`)

// labelNames are the identifiers that hold the alert label: the notifier's
// Label field, the config's AlertLabel and a local copy named for it.
var labelNames = map[string]bool{"Label": true, "AlertLabel": true, "label": true, "alertLabel": true}

// labelOutputCalls parses one Go source and returns the position of every
// output call (on any number of lines) whose arguments name the alert label,
// by a field or variable that holds its value. A fixed message that only names
// the setting's key (ErrAlertLabel's text) carries no value and is allowed.
func labelOutputCalls(name string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return nil, err
	}
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || !outputCall.MatchString(calleeName(call.Fun)) {
			return true
		}
		for _, arg := range call.Args {
			if namesLabel(arg) {
				found = append(found, fset.Position(call.Pos()).String())
				break
			}
		}
		return true
	})
	return found, nil
}

func calleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok && (pkg.Name == "fmt" || pkg.Name == "log" || pkg.Name == "slog" || pkg.Name == "errors") {
			return pkg.Name + f.Sel.Name + "print" // any call on these packages counts
		}
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return ""
}

func namesLabel(expr ast.Expr) bool {
	named := false
	ast.Inspect(expr, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.Ident:
			named = named || labelNames[n.Name]
		case *ast.SelectorExpr:
			named = named || labelNames[n.Sel.Name]
		}
		return !named
	})
	return named
}

// The scan itself is held to account: each of these must be caught, and a
// call that does not carry the label must not be.
func TestLabelOutputCallScanCatchesWhatItShould(t *testing.T) {
	caught := map[string]string{
		"logf with the field":    `n.logf("settled %s", n.cfg.Label)`,
		"logf across lines":      "n.logf(\n\t\"settled %s\",\n\tn.cfg.\n\t\tLabel,\n)",
		"fmt.Printf":             `fmt.Printf("%s", cfg.Ops.AlertLabel)`,
		"slog attribute":         `slog.Info("alert", "label", cfg.Label)`,
		"wrapped error":          `fmt.Errorf("bad: %w", errors.New(label))`,
		"nested in another call": `log.Printf("%s", strings.ToUpper(n.cfg.Label))`,
	}
	for name, call := range caught {
		violations, err := labelOutputCalls("m.go", []byte("package m\nfunc f() {\n"+call+"\n}\n"))
		require.NoError(t, err, name)
		require.NotEmpty(t, violations, name)
	}
	clean := map[string]string{
		"body field":             `body := alertBody{Node: n.cfg.NodeName, Label: n.cfg.Label}`,
		"key in a fixed message": `n.logf("ops.alert_label is not set")`,
		"unrelated log":          `n.logf("settled %s", n.cfg.NodeName)`,
		"error sentinel":         `fmt.Errorf("%w: too long", ErrAlertLabel)`,
	}
	for name, call := range clean {
		violations, err := labelOutputCalls("m.go", []byte("package m\nfunc f() {\n"+call+"\n}\n"))
		require.NoError(t, err, name)
		require.Empty(t, violations, name)
	}
}
