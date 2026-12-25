//go:build linux

package main

import (
	"os"
	"strings"
	"testing"
	"time"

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
// owned by another user is refused, even when another node's directory (owned
// by that very user) was remembered earlier. The earlier directory is not what
// the probe trusts, and it is back in place once the observation is done.
func TestRootObservationRefusesAListenerOfAnotherUser(t *testing.T) {
	asRootWithNoRememberedNode(t)
	// No extra trusted user: the listener's user is only trusted as the node's.
	t.Setenv(trustedListenerUIDsEnv, "")
	deps, node := healthyRootDoctorDeps(t)
	// The listener accepts late, and only once a connection is waiting
	// unaccepted: until it accepts, the kernel's row for the connection has no
	// owner and shows uid 0 or the overflow uid, neither the node's user.
	api, delayed := nodeStatusServerAcceptingAfter(t, "3.10.1", 150*time.Millisecond)
	node.APIURL = api.URL
	// The listener is this test's user. The earlier node's directory is owned
	// by this user, so if the probe still trusted it, the listener would pass.
	// Each probed node's own directory is owned by someone else (root) or by no
	// one the node names (empty): neither makes this user the node's own.
	earlier := t.TempDir()
	if owner, ok := pathOwnerUID(earlier); !ok || int(owner) != os.Getuid() {
		t.Fatalf("the earlier directory is owned by %d (%v), want this user", owner, ok)
	}
	var atProbe string
	deps.runningVersion = func(apiURL string) string {
		if dir := operatorNodeDataDir.Load(); dir != nil {
			atProbe = *dir
		}
		return doctorRunningVersion(apiURL)
	}
	nodeData := node.DataDir
	for name, dir := range map[string]string{"a root-owned directory": "/", "no directory": ""} {
		rememberOperatorDataDir(earlier)
		atProbe = "unset"
		node.DataDir = dir
		if row := rootRows(t, deps, node)["binary.version_match"]; row.Status != doctor.StatusSkipped {
			t.Fatalf("%s: binary.version_match = %+v, want skipped: the listener is not the node's user", name, row)
		}
		if atProbe != dir {
			t.Errorf("%s: the probe trusted %q, want the node's own directory %q", name, atProbe, dir)
		}
		if got := operatorNodeDataDir.Load(); got == nil || *got != earlier {
			remembered := "nothing"
			if got != nil {
				remembered = *got
			}
			t.Errorf("%s: the observation left %q remembered, want the earlier node's %q", name, remembered, earlier)
		}
	}
	// The same listener and the node's real directory reads. The 140 ms check
	// below only confirms the accept happened: a response can only be served
	// after it. The ordering itself (no verdict before the accept) is proved by
	// decidedAfterTheAccept in local_listener_accept_linux_test.go and by the
	// refusal loop above.
	node.DataDir = nodeData
	started := time.Now()
	if row := rootRows(t, deps, node)["binary.version_match"]; row.Status != doctor.StatusFail {
		t.Fatalf("binary.version_match = %+v, want fail", row)
	}
	if waited := time.Since(started); waited < 140*time.Millisecond {
		t.Fatalf("the trusted probe finished after %v, want it to wait for the 150ms accept", waited)
	}
	if delayed.pending.Load() == 0 {
		t.Fatal("no probe met a connection waiting unaccepted, so the delayed accept was not tested")
	}
}
