package gossip_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type registrationScan struct {
	function string
	api      bool
	methods  map[string]string
}

var v3RouteMethods = map[string]string{
	"/submit": http.MethodPost, "/lookup": http.MethodPost,
	"/listTopicManagers": http.MethodGet, "/listLookupServiceProviders": http.MethodGet,
	"/arc-ingest": http.MethodPost, "/requestSyncResponse": http.MethodPost,
	"/requestForeignGASPNode": http.MethodPost,
}

func registeredSweepRoutes(t *testing.T) map[string]struct{} {
	t.Helper()
	routes := make(map[string]struct{})
	collectRegisteredRoutes(t, "../api/routes.go", registrationScan{function: "routes", api: true}, routes)
	collectRegisteredRoutes(t, "../overlay/v3engine/handlers.go", registrationScan{function: "Register", methods: v3RouteMethods}, routes)
	collectRegisteredRoutes(t, "../overlay/legacyshim/routes.go", registrationScan{function: "Register"}, routes)
	return routes
}

func collectRegisteredRoutes(t *testing.T, filename string, scan registrationScan, routes map[string]struct{}) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filename, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found, err := scanRegistrationAST(file, scan)
	if err != nil {
		t.Fatalf("%s: %v", filename, err)
	}
	for route := range found {
		routes[route] = struct{}{}
	}
}

func scanRegistrationSource(source string, scan registrationScan) (map[string]struct{}, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "fixture.go", source, 0)
	if err != nil {
		return nil, err
	}
	return scanRegistrationAST(file, scan)
}

func scanRegistrationAST(file *ast.File, scan registrationScan) (map[string]struct{}, error) {
	constants := collectStringConstants(file)
	var target *ast.FuncDecl
	for _, declaration := range file.Decls {
		fn, ok := declaration.(*ast.FuncDecl)
		if ok && fn.Name.Name == scan.function {
			if target != nil {
				return nil, fmt.Errorf("multiple %s registration functions", scan.function)
			}
			target = fn
		}
	}
	if target == nil {
		return nil, fmt.Errorf("registration function %s not found", scan.function)
	}

	routes := make(map[string]struct{})
	recognizedSelectors := make(map[*ast.SelectorExpr]struct{})
	var scanErr error
	ast.Inspect(target.Body, func(node ast.Node) bool {
		if scanErr != nil {
			return false
		}
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			if callUsesRegistrar(call) {
				scanErr = fmt.Errorf("unrecognized route registration call")
				return false
			}
			return true
		}
		paidRoute := scan.api && selector.Sel.Name == "mountPaidRoute"
		if !isRouteRegistrar(selector.X) && !paidRoute {
			if selector.Sel.Name == "HandleFunc" || selector.Sel.Name == "Handle" || callUsesRegistrar(call) {
				scanErr = fmt.Errorf("unrecognized route registrar for %s", selector.Sel.Name)
				return false
			}
			return true
		}
		if selector.Sel.Name != "HandleFunc" && selector.Sel.Name != "Handle" && !paidRoute {
			scanErr = fmt.Errorf("unrecognized route registration call %s", selector.Sel.Name)
			return false
		}
		if len(call.Args) != 2 {
			scanErr = fmt.Errorf("%s registration has %d arguments", selector.Sel.Name, len(call.Args))
			return false
		}
		recognizedSelectors[selector] = struct{}{}
		pattern, err := resolveRoutePattern(call.Args[0], constants, nil)
		if err != nil {
			scanErr = err
			return false
		}
		if strings.HasPrefix(pattern, "OPTIONS ") {
			return true
		}
		if scan.api {
			if !strings.HasPrefix(pattern, "GET ") || outermostPrivateWrapper(call.Args[1]) {
				return true
			}
			routes[pattern] = struct{}{}
			return true
		}
		if scan.methods != nil {
			method, known := scan.methods[pattern]
			if !known {
				scanErr = fmt.Errorf("v3 registration %q has no declared valid method", pattern)
				return false
			}
			pattern = method + " " + pattern
		}
		routes[pattern] = struct{}{}
		return true
	})
	if scanErr == nil {
		ast.Inspect(target.Body, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "HandleFunc" && selector.Sel.Name != "Handle" &&
				!(scan.api && selector.Sel.Name == "mountPaidRoute") {
				return true
			}
			if _, recognized := recognizedSelectors[selector]; !recognized {
				scanErr = fmt.Errorf("route registrar %s used outside a recognized direct call", selector.Sel.Name)
				return false
			}
			return true
		})
	}
	return routes, scanErr
}

func callUsesRegistrar(call *ast.CallExpr) bool {
	for _, argument := range call.Args {
		if isRouteRegistrar(argument) {
			return true
		}
	}
	return false
}

func isRouteRegistrar(expr ast.Expr) bool {
	switch value := expr.(type) {
	case *ast.Ident:
		return value.Name == "mux"
	case *ast.SelectorExpr:
		return value.Sel.Name == "mux"
	default:
		return false
	}
}

func collectStringConstants(file *ast.File) map[string]ast.Expr {
	constants := make(map[string]ast.Expr)
	ast.Inspect(file, func(node ast.Node) bool {
		declaration, ok := node.(*ast.GenDecl)
		if !ok || declaration.Tok != token.CONST {
			return true
		}
		for _, spec := range declaration.Specs {
			values := spec.(*ast.ValueSpec)
			for i, name := range values.Names {
				if i < len(values.Values) {
					constants[name.Name] = values.Values[i]
				}
			}
		}
		return false
	})
	return constants
}

func resolveRoutePattern(expr ast.Expr, constants map[string]ast.Expr, seen map[string]bool) (string, error) {
	switch value := expr.(type) {
	case *ast.BasicLit:
		if value.Kind != token.STRING {
			break
		}
		pattern, err := strconv.Unquote(value.Value)
		if err == nil {
			return pattern, nil
		}
	case *ast.Ident:
		if seen == nil {
			seen = make(map[string]bool)
		}
		if seen[value.Name] {
			return "", fmt.Errorf("cyclic route pattern constant %s", value.Name)
		}
		constant, ok := constants[value.Name]
		if ok {
			seen[value.Name] = true
			return resolveRoutePattern(constant, constants, seen)
		}
	}
	return "", fmt.Errorf("route pattern must be a string literal or resolvable string constant")
}

func outermostPrivateWrapper(handler ast.Expr) bool {
	call, ok := handler.(*ast.CallExpr)
	if !ok {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	return selector.Sel.Name == "requireAuth" || selector.Sel.Name == "requireAuthSSE" || selector.Sel.Name == "requireOperator"
}

func routesMissingFixtures(registered, fixtures map[string]struct{}) []string {
	missing := make([]string, 0)
	for route := range registered {
		if _, found := fixtures[route]; !found {
			missing = append(missing, route)
		}
	}
	sort.Strings(missing)
	return missing
}

func TestRouteScannerFindsHandleWithoutFixture(t *testing.T) {
	routes, err := scanRegistrationSource(`package fixture
func (s *Server) routes() { s.mux.Handle("GET /missing-handle", handler) }`, registrationScan{function: "routes", api: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, found := routes["GET /missing-handle"]; !found {
		t.Fatal("Handle route without a fixture escaped registration coverage")
	}
	if missing := routesMissingFixtures(routes, nil); len(missing) != 1 || missing[0] != "GET /missing-handle" {
		t.Fatalf("Handle route did not fail missing-fixture coverage: %v", missing)
	}
}

func TestRouteScannerFindsConstantPatternWithoutFixture(t *testing.T) {
	routes, err := scanRegistrationSource(`package fixture
const missingRoute = "GET /missing-constant"
func (s *Server) routes() { s.mux.HandleFunc(missingRoute, handler) }`, registrationScan{function: "routes", api: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, found := routes["GET /missing-constant"]; !found {
		t.Fatal("constant-pattern route without a fixture escaped registration coverage")
	}
	if missing := routesMissingFixtures(routes, nil); len(missing) != 1 || missing[0] != "GET /missing-constant" {
		t.Fatalf("constant route did not fail missing-fixture coverage: %v", missing)
	}
}

func TestRouteScannerRejectsUnknownPatternsAndRegistrars(t *testing.T) {
	fixtures := []string{
		`package fixture
func (s *Server) routes() { s.mux.HandleFunc("GET "+path, handler) }`,
		`package fixture
func (s *Server) routes() { s.mux.Register("GET /missing", handler) }`,
		`package fixture
func (s *Server) routes() { registerRoute(s.mux, "GET /missing", handler) }`,
		`package fixture
func (s *Server) routes() {
	register := s.mux.HandleFunc
	register("GET /missing", handler)
}`,
	}
	for _, source := range fixtures {
		if _, err := scanRegistrationSource(source, registrationScan{function: "routes", api: true}); err == nil {
			t.Fatal("fail-closed scanner accepted an unrecognized registration")
		}
	}
}
