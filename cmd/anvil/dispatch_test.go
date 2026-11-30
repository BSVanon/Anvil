package main

import "testing"

// With no arguments the binary runs the node, so dispatch must report
// "not a subcommand" rather than index past the end of args.
func TestDispatchNoArgsRunsNode(t *testing.T) {
	for _, args := range [][]string{nil, {}} {
		if dispatch(args) {
			t.Fatalf("dispatch(%v) = true, want false (run the node)", args)
		}
	}
}
