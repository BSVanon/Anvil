//go:build linux

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// asRootWithNoRememberedNode is root's timer run: effective uid 0, and no
// node loaded by the CLI before the writer asks the daemons.
func asRootWithNoRememberedNode(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the listener below would be root's own, which is always trusted")
	}
	previous := effectiveUID
	effectiveUID = func() int { return 0 }
	operatorNodeDataDir.Store(nil)
	t.Cleanup(func() { effectiveUID = previous; operatorNodeDataDir.Store(nil) })
}

// nodeWithAPIAt points the node's config at a daemon reporting version.
func nodeWithAPIAt(t *testing.T, deps rootDoctorDeps, node rootDoctorNode, version string) {
	t.Helper()
	api := nodeStatusServer(t, version)
	port := api.URL[strings.LastIndex(api.URL, ":")+1:]
	config := "[node]\ndata_dir = \"" + node.DataDir + "\"\napi_listen = \"127.0.0.1:" + port + "\"\n"
	if err := os.WriteFile(node.ConfigPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

func versionRow(t *testing.T, deps rootDoctorDeps, node rootDoctorNode) doctor.Result {
	t.Helper()
	file, _, _ := readWrittenRootObservation(t, doctor.RootObservationPath(deps.observationDir, node.ConfigPath))
	for _, result := range file.Results {
		if result.ID == "binary.version_match" {
			return result
		}
	}
	t.Fatal("no binary.version_match row")
	return doctor.Result{}
}

// Root's timer runs as uid 0 with no node remembered, and the daemon runs as
// the owner of the node's data directory: each root path trusts that user
// for the node it asks, so an older daemon reads fail, not skipped.
func TestRootObservationReadsTheDaemonVersionOfTheNodesOwnUser(t *testing.T) {
	for name, run := range map[string]func(deps rootDoctorDeps){
		"the timer": func(deps rootDoctorDeps) {
			if err := writeRootObservations(deps, rootWriterNow); err != nil {
				t.Fatal(err)
			}
		},
		"the deploy install": func(deps rootDoctorDeps) {
			if err := installDoctorObserveUnitsAndObserve(deps, rootWriterNow); err != nil {
				t.Fatal(err)
			}
		},
		"the root doctor run": func(deps rootDoctorDeps) {
			previousProvider, previousSupported := rootDoctorDepsProvider, rootObservationSupported
			rootDoctorDepsProvider = func() rootDoctorDeps { return deps }
			rootObservationSupported = true
			t.Cleanup(func() { rootDoctorDepsProvider, rootObservationSupported = previousProvider, previousSupported })
			finishDoctorRootObservation(false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			asRootWithNoRememberedNode(t)
			deps, node, _ := firstObservationDeps(t)
			nodeWithAPIAt(t, deps, node, "3.10.1")
			deps.runningVersion = doctorRunningVersion
			run(deps)
			if row := versionRow(t, deps, node); row.Status != doctor.StatusFail {
				t.Fatalf("binary.version_match = %+v, want fail: installed 3.10.2, daemon 3.10.1", row)
			}
		})
	}
}

// Only the node's own user is trusted, and only for that node: a listener
// owned by another user is refused, even when another node's directory was
// the one last trusted.
func TestRootObservationRefusesAListenerOfAnotherUser(t *testing.T) {
	asRootWithNoRememberedNode(t)
	deps, node := healthyRootDoctorDeps(t)
	api := nodeStatusServer(t, "3.10.1")
	deps.runningVersion = doctorRunningVersion
	node.APIURL = api.URL
	// The listener is this test's user. The node's directory is owned by root
	// (uid 0) and the previous node's directory by this user: neither makes
	// this user the node's own.
	previousNode := node.DataDir
	rememberOperatorDataDir(previousNode)
	node.DataDir = "/"
	if row := rootRows(t, deps, node)["binary.version_match"]; row.Status != doctor.StatusSkipped {
		t.Fatalf("binary.version_match = %+v, want skipped: the listener is not the node's user", row)
	}
	// The same listener and the node's real directory reads.
	node.DataDir = previousNode
	if row := rootRows(t, deps, node)["binary.version_match"]; row.Status != doctor.StatusFail {
		t.Fatalf("binary.version_match = %+v, want fail", row)
	}
}
