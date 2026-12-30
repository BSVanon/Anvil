package logscrub

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

//go:embed dependency_unreachable.txt
var dependencyUnreachable string

type listedPackage struct {
	ImportPath, Dir   string
	Standard          bool
	Module            *listedModule
	GoFiles, CgoFiles []string
	Imports           []string
}

type listedModule struct {
	Path, Version string
	Main          bool
	Replace       *listedModule
}

type logSite struct {
	id, sink, message string
	literal           bool
}

func TestPinnedDependencyLogInventory(t *testing.T) {
	root := filepath.Join("..", "..")
	sums, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	pinned := make(map[string]bool)
	for line := range strings.Lines(string(sums)) {
		fields := strings.Fields(line)
		if len(fields) == 3 {
			pinned[fields[0]+" "+fields[1]] = true
		}
	}
	deps := listDependencies(t, root, "./cmd/anvil")
	var typed []string
	var sites []logSite
	for _, pkg := range deps {
		mod := pkg.Module
		if !pinned[mod.Path+" "+mod.Version] {
			t.Fatalf("%s is not pinned to module source in go.sum", pkg.ImportPath)
		}
		if mod.Replace != nil {
			const localMiddleware = "./third_party/go-bsv-middleware"
			if mod.Path != "github.com/bsv-blockchain/go-bsv-middleware" || mod.Replace.Path != localMiddleware {
				t.Fatalf("review source replacement for %s: %s", mod.Path, mod.Replace.Path)
			}
		}
		fset := token.NewFileSet()
		for _, name := range slices.Concat(pkg.GoFiles, pkg.CgoFiles) {
			file, err := parser.ParseFile(fset, filepath.Join(pkg.Dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			sites = append(sites, scanDirectStreams(pkg, fset, file)...)
		}
		if slices.Contains(pkg.Imports, "log") || slices.Contains(pkg.Imports, "log/slog") {
			typed = append(typed, pkg.ImportPath)
		}
	}
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Dir: root,
		BuildFlags: []string{"-mod=readonly"}, Env: goEnvironment()}, typed...)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		if len(pkg.Errors) != 0 {
			t.Fatalf("type-check %s: %v", pkg.PkgPath, pkg.Errors)
		}
		for _, file := range pkg.Syntax {
			sites = append(sites, scanLogCalls(deps[pkg.PkgPath], pkg, file)...)
		}
	}
	for _, problem := range checkInventory(sites, dependencyMessages, dependencyUnreachable) {
		t.Error(problem)
	}
}

func goEnvironment() []string {
	// Use the same Go tool as the test executable. Module resolution uses the
	// pinned go.mod and go.sum, including on a clean cache.
	return append(os.Environ(), "PATH="+filepath.Join(runtime.GOROOT(), "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GOTOOLCHAIN=local")
}

func listDependencies(t *testing.T, dir, pattern string) map[string]listedPackage {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(runtime.GOROOT(), "bin", "go"), "list", "-deps",
		"-json=ImportPath,Dir,Standard,Module,GoFiles,CgoFiles,Imports", "-mod=readonly", pattern)
	cmd.Dir = dir
	cmd.Env = goEnvironment()
	out, err := cmd.Output()
	if err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			t.Fatalf("go list: %v: %s", err, failure.Stderr)
		}
		t.Fatal(err)
	}
	pkgs := make(map[string]listedPackage)
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg listedPackage
		err := decoder.Decode(&pkg)
		if err == io.EOF {
			return pkgs
		}
		if err != nil {
			t.Fatal(err)
		}
		if !pkg.Standard && pkg.Module != nil && !pkg.Module.Main {
			pkgs[pkg.ImportPath] = pkg
		}
	}
}

func scanLogCalls(dep listedPackage, pkg *packages.Package, file *ast.File) []logSite {
	var sites []logSite
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		var fn *types.Func
		switch expr := call.Fun.(type) {
		case *ast.Ident:
			fn, _ = pkg.TypesInfo.Uses[expr].(*types.Func)
		case *ast.SelectorExpr:
			fn, _ = pkg.TypesInfo.Uses[expr.Sel].(*types.Func)
		}
		if fn == nil || fn.Pkg() == nil {
			return true
		}
		var index int
		switch fn.Pkg().Path() {
		case "log/slog":
			switch strings.TrimSuffix(fn.Name(), "Context") {
			case "Debug", "Info", "Warn", "Error":
				if strings.HasSuffix(fn.Name(), "Context") {
					index = 1
				}
			case "Log", "LogAttrs":
				index = 2
			default:
				return true
			}
		case "log":
			switch fn.Name() {
			case "Print", "Printf", "Println", "Fatal", "Fatalf", "Fatalln", "Panic", "Panicf", "Panicln":
			default:
				return true
			}
		default:
			return true
		}
		if sig := fn.Type().(*types.Signature); sig.Recv() != nil {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if selection := pkg.TypesInfo.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
					index++
				}
			}
		}
		sites = append(sites, newLogSite(dep, pkg.Fset.Position(call.Pos()), fn.Pkg().Path()+"."+fn.Name(), call.Args, index))
		return true
	})
	return sites
}

func scanDirectStreams(dep listedPackage, fset *token.FileSet, file *ast.File) []logSite {
	imports := make(map[string]string)
	for _, imp := range file.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := filepath.Base(path)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = path
	}
	var sites []logSite
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		path := importedPackage(imports, sel.X)
		pos := fset.Position(call.Pos())
		switch path {
		case "fmt":
			switch sel.Sel.Name {
			case "Print", "Printf", "Println":
				sites = append(sites, newLogSite(dep, pos, "fmt."+sel.Sel.Name, call.Args, 0))
			case "Fprint", "Fprintf", "Fprintln":
				if len(call.Args) > 0 && stdStream(imports, call.Args[0]) {
					sites = append(sites, newLogSite(dep, pos, "fmt."+sel.Sel.Name, call.Args, 1))
				}
			}
		case "io", "log", "log/slog":
			index := -1
			switch {
			case path == "io" && sel.Sel.Name == "WriteString":
				index = 1
			case path == "log" && sel.Sel.Name == "New",
				path == "log/slog" && (sel.Sel.Name == "NewTextHandler" || sel.Sel.Name == "NewJSONHandler"):
				index = len(call.Args) // logger constructors have no message argument
			}
			if index >= 0 && len(call.Args) > 0 && stdStream(imports, call.Args[0]) {
				sites = append(sites, newLogSite(dep, pos, path+"."+sel.Sel.Name, call.Args, index))
			}
		}
		switch sel.Sel.Name {
		case "Write", "WriteAt", "WriteString":
			if stdStream(imports, sel.X) {
				sites = append(sites, newLogSite(dep, pos, "os.Std*."+sel.Sel.Name, call.Args, 0))
			} else if len(call.Args) > 0 && osFilePointer(imports, sel.X) && stdStream(imports, call.Args[0]) {
				sites = append(sites, newLogSite(dep, pos, "os.Std*."+sel.Sel.Name, call.Args, 1))
			}
		}
		return true
	})
	return sites
}

func stdStream(imports map[string]string, expr ast.Expr) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	return ok && importedPackage(imports, sel.X) == "os" && (sel.Sel.Name == "Stdout" || sel.Sel.Name == "Stderr")
}

func importedPackage(imports map[string]string, expr ast.Expr) string {
	id, ok := expr.(*ast.Ident)
	if ok && id.Obj == nil {
		return imports[id.Name]
	}
	return ""
}

func osFilePointer(imports map[string]string, expr ast.Expr) bool {
	ptr, ok := ast.Unparen(expr).(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := ast.Unparen(ptr.X).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "File" && importedPackage(imports, sel.X) == "os"
}

func newLogSite(dep listedPackage, pos token.Position, sink string, args []ast.Expr, index int) logSite {
	id := fmt.Sprintf("%s %s/%s:%d", dep.Module.Version, dep.ImportPath, filepath.Base(pos.Filename), pos.Line)
	site := logSite{id: id, sink: sink}
	if index < len(args) {
		if lit, ok := args[index].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			site.message, _ = strconv.Unquote(lit.Value)
			site.literal = true
		}
	}
	return site
}

func checkInventory(sites []logSite, messageTable, exceptions string) []string {
	rows := make(map[string][]string)
	var problems []string
	for i, table := range []string{messageTable, exceptions} {
		for line := range strings.Lines(table) {
			line = strings.TrimSuffix(line, "\n")
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Split(line, "\t")
			if len(fields) < 2 || len(fields) == 4 || len(fields) > 5 || fields[1] == "" || rows[fields[0]] != nil {
				problems = append(problems, "invalid or duplicate inventory entry: "+line)
				continue
			}
			if i == 1 {
				fields = fields[:1]
			}
			rows[fields[0]] = fields
		}
	}
	slices.SortFunc(sites, func(a, b logSite) int { return strings.Compare(a.id, b.id) })
	for _, site := range sites {
		fields := rows[site.id]
		delete(rows, site.id)
		if len(fields) == 0 {
			problems = append(problems, fmt.Sprintf("unlisted dependency log call: %s\t%s\t%t\t%q", site.id, site.sink, site.literal, site.message))
		} else if len(fields) > 1 && (!site.literal || !strings.HasPrefix(site.sink, "log/slog.") || fields[1] != strconv.Quote(site.message)) {
			problems = append(problems, "dependency literal changed: "+site.id)
		}
	}
	for id := range rows {
		problems = append(problems, "stale dependency log entry: "+id)
	}
	return problems
}

func TestDependencyInventoryRejectsNewFixtureCall(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module example.invalid/fixture\n\ngo 1.27.5\n",
		"fixture.go": "package fixture\nimport (\"fmt\"; stream \"io\"; \"log\"; \"log/slog\"; \"os\")\nfunc run() {\n" +
			"slog.Info(\"known\")\n" +
			"slog.Warn(\"new call\")\n" +
			"fmt.Fprintln(os.Stderr, \"new direct write\")\n" +
			"stream.WriteString(os.Stdout, \"new io write\")\n" +
			"os.Stderr.WriteString(\"new file string\")\n" +
			"os.Stdout.Write([]byte(\"new file bytes\"))\n" +
			"(*os.File).WriteString(os.Stdout, \"new file method expression\")\n" +
			"log.New(os.Stderr, \"\", 0)\n" +
			"slog.New(slog.NewTextHandler(os.Stdout, nil))\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pkgs, err := packages.Load(&packages.Config{Dir: root, Mode: packages.LoadSyntax, Env: goEnvironment()}, ".")
	if err != nil || len(pkgs) != 1 || len(pkgs[0].Errors) != 0 {
		t.Fatalf("load fixture: %v %v", pkgs, err)
	}
	dep := listedPackage{ImportPath: pkgs[0].PkgPath, Module: &listedModule{Version: "v0.0.0"}}
	pkg := pkgs[0]
	sites := scanLogCalls(dep, pkg, pkg.Syntax[0])
	sites = append(sites, scanDirectStreams(dep, pkg.Fset, pkg.Syntax[0])...)
	table := "v0.0.0 example.invalid/fixture/fixture.go:4\t\"known\"\n"
	expected := map[int]string{
		5: `log/slog.Warn` + "\ttrue\t\"new call\"", 6: `fmt.Fprintln` + "\ttrue\t\"new direct write\"",
		7: `io.WriteString`, 8: `os.Std*.WriteString`, 9: `os.Std*.Write`, 10: `os.Std*.WriteString`,
		11: `log.New`, 12: `log/slog.NewTextHandler`,
	}
	got := checkInventory(sites, table, "")
	if len(got) != len(expected) {
		t.Errorf("inventory reported %d calls, want %d: %v", len(got), len(expected), got)
	}
	table += "v0.0.0 example.invalid/fixture/fixture.go:5\t\"new call\"\n"
	var exceptions strings.Builder
	for line, sink := range expected {
		id := fmt.Sprintf("v0.0.0 example.invalid/fixture/fixture.go:%d", line)
		if !slices.ContainsFunc(got, func(problem string) bool {
			return strings.HasPrefix(problem, "unlisted dependency log call: "+id+"\t"+sink+"\t") ||
				problem == "unlisted dependency log call: "+id+"\t"+sink
		}) {
			t.Errorf("missing unlisted %s at %s", sink, id)
		}
		if line != 5 {
			fmt.Fprintln(&exceptions, id+"\tuninvoked fixture function")
		}
	}
	if got := checkInventory(sites, table, exceptions.String()); len(got) != 0 {
		t.Fatalf("inventory rejected reviewed fixture calls: %v", got)
	}
}
