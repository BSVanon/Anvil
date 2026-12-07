package gossip

import (
	"fmt"
	"go/types"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
)

// callbackInterfaces are the interfaces library code calls back into: the
// overlay engine's topic managers, lookup services and storage, and the GASP
// storage. The engine and the GASP code are not Anvil functions, so a call
// that goes out of Anvil into them and back into one of these methods has no
// edge in the Anvil-only graph that starts at the named sources. Every Anvil
// method that implements one of these interfaces is therefore a source too.
var callbackInterfaces = []guardSymbol{
	{pkg: "github.com/bsv-blockchain/go-overlay-services/pkg/core/engine", name: "TopicManager"},
	{pkg: "github.com/bsv-blockchain/go-overlay-services/pkg/core/engine", name: "LookupService"},
	{pkg: "github.com/bsv-blockchain/go-overlay-services/pkg/core/engine", name: "Storage"},
	{pkg: "github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp", name: "Storage"},
}

// callbackSources returns every Anvil method that implements one of the
// callbackInterfaces, found by types.Implements over each named type of each
// Anvil package (the type or a pointer to it), not by a list.
func callbackSources(t *testing.T, program *ssa.Program, functions map[*ssa.Function]bool) []*ssa.Function {
	t.Helper()
	var interfaces []*types.Interface
	for _, want := range callbackInterfaces {
		var found *types.Interface
		for _, pkg := range program.AllPackages() {
			if pkg.Pkg.Path() != want.pkg {
				continue
			}
			if object := pkg.Pkg.Scope().Lookup(want.name); object != nil {
				found, _ = object.Type().Underlying().(*types.Interface)
			}
		}
		if found == nil {
			t.Fatalf("callback interface %s.%s is not in the loaded program", want.pkg, want.name)
		}
		interfaces = append(interfaces, found)
	}
	seen := make(map[*ssa.Function]bool)
	var sources []*ssa.Function
	for _, pkg := range program.AllPackages() {
		if !strings.HasPrefix(pkg.Pkg.Path(), anvilModule+"/") {
			continue
		}
		for _, member := range pkg.Members {
			typeMember, ok := member.(*ssa.Type)
			if !ok {
				continue
			}
			named, ok := typeMember.Type().(*types.Named)
			if !ok || named.TypeParams().Len() != 0 {
				continue
			}
			if _, isInterface := named.Underlying().(*types.Interface); isInterface {
				continue
			}
			for _, candidate := range []types.Type{named, types.NewPointer(named)} {
				for _, iface := range interfaces {
					if !types.Implements(candidate, iface) {
						continue
					}
					for i := 0; i < iface.NumMethods(); i++ {
						method := iface.Method(i)
						selection := program.MethodSets.MethodSet(candidate).Lookup(method.Pkg(), method.Name())
						if selection == nil {
							continue
						}
						function := program.MethodValue(selection)
						if function == nil || !functions[function] || seen[function] {
							continue
						}
						seen[function] = true
						sources = append(sources, function)
					}
				}
			}
		}
	}
	if len(sources) == 0 {
		t.Fatal("no Anvil method implements an overlay callback interface; the callback sources are vacuous")
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].String() < sources[j].String() })
	return sources
}

// TestCallbackSourcesFindEveryImplementer pins that the discovery reaches the
// known implementers, so a change that stops finding them cannot pass by
// finding nothing to check.
func TestCallbackSourcesFindEveryImplementer(t *testing.T) {
	_, functions, program := loadIngressProgram(t)
	found := make(map[string]bool)
	for _, source := range callbackSources(t, program, functions) {
		found[source.String()] = true
	}
	for _, want := range []string{
		"(*" + anvilModule + "/internal/overlay/declared/admission.TopicManager).IdentifyAdmissibleOutputs",
		"(*" + anvilModule + "/internal/overlay/topics.Adapter).IdentifyAdmissibleOutputs",
	} {
		if !found[want] {
			t.Errorf("callback sources do not include %s; found %d", want, len(found))
		}
	}
	t.Log(fmt.Sprintf("%d callback sources", len(found)))
}
