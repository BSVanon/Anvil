package testlog

import (
	"net/http"
	"reflect"
	"testing"
)

// ServeMux has no public enumeration method. Read its routing tree after all
// registrations so this test also sees dynamic registrations and both map
// layouts. A change to net/http's representation must fail the inventory test.
func MuxPatterns(t *testing.T, mux *http.ServeMux) []string {
	t.Helper()
	root := reflect.ValueOf(mux).Elem().FieldByName("tree")
	if !root.IsValid() {
		t.Fatal("update ServeMux inventory for this Go version")
	}
	var patterns []string
	var visit func(reflect.Value)
	visit = func(node reflect.Value) {
		if p := node.FieldByName("pattern"); !p.IsNil() {
			patterns = append(patterns, p.Elem().FieldByName("str").String())
		}
		for _, name := range []string{"multiChild", "emptyChild"} {
			if child := node.FieldByName(name); !child.IsNil() {
				visit(child.Elem())
			}
		}
		children := node.FieldByName("children")
		list := children.FieldByName("s")
		for i := 0; i < list.Len(); i++ {
			visit(list.Index(i).FieldByName("value").Elem())
		}
		entries := children.FieldByName("m").MapRange()
		for entries.Next() {
			visit(entries.Value().Elem())
		}
	}
	visit(root)
	if len(patterns) == 0 {
		t.Fatal("ServeMux inventory is empty")
	}
	return patterns
}
