package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func liveLiteralIn(t *testing.T, body string) bool {
	t.Helper()
	src := "package p\nfunc wire() {\n" + body + "\n}\n"
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	fd := file.Decls[0].(*ast.FuncDecl)
	return liveStartedLiteral(fd.Body.List, "rt", "startGASP", "policy", "named", "namedFn", []string{"cfg", "mgr"}, "", false)
}

// The pin on the live GASP start refuses the contrived rewrites that keep the
// call's text but change what it does, and still accepts the equivalent form
// that binds the callee first.
func TestRequireLiveStartedLiteralShapes(t *testing.T) {
	const call = `rt.startGASP(policy{named: namedFn(cfg, mgr)})`
	for name, tc := range map[string]struct {
		body string
		live bool
	}{
		"plain":                {`if rt.startGASP != nil { ` + call + ` }`, true},
		"bound callee":         {`if start := rt.startGASP; start != nil { start(policy{named: namedFn(cfg, mgr)}) }`, true},
		"bound but wrong cond": {`if start := rt.startGASP; rt.startGASP != nil { start(policy{named: namedFn(cfg, mgr)}) }`, false},
		"bound other field":    {`if start := rt.other; start != nil { start(policy{named: namedFn(cfg, mgr)}) }`, false},
		"shadowed manager":     {`if rt.startGASP != nil { mgr := (*M)(nil); ` + call + ` }`, false},
		"shadowed by var":      {`if rt.startGASP != nil { var cfg *C; ` + call + ` }`, false},
		"return before":        {`if rt.startGASP != nil { return; ` + call + ` }`, false},
		"goto before":          {`if rt.startGASP != nil { goto done; ` + call + `; done: }`, false},
		"unrelated statement":  {`if rt.startGASP != nil { x := 1; _ = x; ` + call + ` }`, true},
		"assignment kept":      {`if rt.startGASP != nil { mgr = other; ` + call + ` }`, true},
		"dead branch":          {`if false { ` + call + ` }`, false},
		"wrong args":           {`if rt.startGASP != nil { rt.startGASP(policy{named: namedFn(cfg, nil)}) }`, false},
	} {
		if got := liveLiteralIn(t, tc.body); got != tc.live {
			t.Errorf("%s: live = %v, want %v", name, got, tc.live)
		}
	}
}
