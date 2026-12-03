package main

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
)

// bootAgain is a fresh process for the same node: same config, same data dir.
func (n *bootNode) bootAgain() *bootNode {
	return &bootNode{
		meshListen: n.meshListen, apiListen: n.apiListen, configPath: n.configPath, dataDir: n.dataDir,
		identity: n.identity, wif: n.wif, authToken: n.authToken,
		done: make(chan struct{}), cmd: exec.Command(n.cmd.Path, "-test.run=^$"),
	}
}

func (n *bootNode) operatorTraffic(t *testing.T) counters.OperatorView {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+n.apiListen+"/admin/node", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+n.authToken)
	resp, err := bootHTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var node struct {
		Traffic counters.OperatorView `json:"traffic"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&node) != nil {
		t.Fatalf("/admin/node = %d", resp.StatusCode)
	}
	return node.Traffic
}

func (n *bootNode) lookupOnce(t *testing.T) {
	t.Helper()
	resp, err := bootHTTPClient.Get("http://" + n.apiListen + "/overlay/lookup?topic=tm_test")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/overlay/lookup = %d", resp.StatusCode)
	}
}

// Counters survive a restart: counts stored before the first boot are read
// at boot, the node adds its own, a clean stop flushes them, and a second
// process reads the sum.
func TestTrafficCountersSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts node subprocesses")
	}
	node := newBootNode(t, "traffic", "")

	seed := counters.NewRegistry()
	if err := seed.Open(node.dataDir); err != nil {
		t.Fatal(err)
	}
	seed.Counter(counters.LookupsAnswered).Add(40)
	seed.Earn("direct", 1234)
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	node.start(t)
	node.waitForReady(t)
	if got := node.operatorTraffic(t).Families[counters.LookupsAnswered].Total; got != 40 {
		t.Fatalf("lookups after boot = %d, want the stored 40", got)
	}
	for i := 0; i < 3; i++ {
		node.lookupOnce(t)
	}
	if got := node.operatorTraffic(t).Families[counters.LookupsAnswered].Total; got != 43 {
		t.Fatalf("lookups after three requests = %d, want 43", got)
	}
	node.stop(t) // SIGTERM: a clean stop flushes the counters

	again := node.bootAgain()
	again.start(t)
	again.waitForReady(t)
	view := again.operatorTraffic(t)
	if got := view.Families[counters.LookupsAnswered].Total; got != 43 {
		t.Fatalf("lookups after restart = %d, want 43", got)
	}
	if got := view.Earnings["direct"].Total; got != 1234 {
		t.Fatalf("earnings after restart = %d, want 1234", got)
	}
	again.stop(t)
}
