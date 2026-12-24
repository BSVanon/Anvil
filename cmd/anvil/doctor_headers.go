package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/diagnostics"
	"github.com/BSVanon/Anvil/internal/headers"
)

// headerRulesLine is doctor's Config line for [bsv] header_rules_enforce:
// ok is false when the header rules run in observe mode.
func headerRulesLine(bsv config.BSVConfig) (ok bool, line string) {
	if bsv.HeaderRulesEnforce {
		return true, "header rules enforced ([bsv] header_rules_enforce)"
	}
	return false, headerRulesOffWarning
}

func doctorHeaderRules(bsv config.BSVConfig) {
	if ok, line := headerRulesLine(bsv); ok {
		pass("%s", line)
	} else {
		warn("%s", line)
	}
}

// headerIntegrityStatus is the part of /status the header-integrity check
// reads: headers.checkpoint and headers.rules.damage
// (internal/api/handlers_status_headers.go).
type headerIntegrityStatus struct {
	Headers struct {
		Height     uint32 `json:"height"`
		Checkpoint *struct {
			Height     uint32 `json:"height"`
			Hash       string `json:"hash"`
			State      string `json:"state"`
			StoredHash string `json:"stored_hash"`
			Error      string `json:"error"`
		} `json:"checkpoint"`
		Rules *struct {
			Damage *struct {
				Height uint32 `json:"height"`
				Kind   string `json:"kind"`
				Error  string `json:"error"`
			} `json:"damage"`
		} `json:"rules"`
	} `json:"headers"`
}

// problem describes what a header rebuild would repair, or "" when /status
// reports nothing. A node that does not report these fields (an older one)
// reports nothing.
func (s headerIntegrityStatus) problem() string {
	if cp := s.Headers.Checkpoint; cp != nil {
		switch cp.State {
		case headers.CheckpointMismatch:
			return fmt.Sprintf("header store disagrees with the checkpoint: it holds block %s at height %d, the checkpoint is %s",
				cp.StoredHash, cp.Height, cp.Hash)
		case headers.CheckpointUnreadable:
			return fmt.Sprintf("header store cannot read its block at the checkpoint height %d (%s)", cp.Height, cp.Error)
		}
	}
	if r := s.Headers.Rules; r != nil && r.Damage != nil {
		return fmt.Sprintf("header store damaged at height %d (%s: %s)", r.Damage.Height, r.Damage.Kind, r.Damage.Error)
	}
	return ""
}

func fetchHeaderIntegrity(apiURL string) (headerIntegrityStatus, bool) {
	var st headerIntegrityStatus
	client := doctorStatusClient(apiURL, 2*time.Second)
	resp, err := client.Get(apiURL + "/status")
	if err != nil {
		return st, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return st, false
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, doctorStatusMaxBody)).Decode(&st); err != nil {
		return st, false
	}
	return st, true
}

// checkHeaderIntegrity is doctor's header-rebuild trigger beside the
// prev-hash-mismatch one: a stored chain that disagrees with the checkpoint,
// a checkpoint block that cannot be read, or damage found in the stored
// headers. Sync goes on in each case, so neither the lag nor the sync error
// shows it; the remedy is the same rebuild. Returns the unresolved count.
func checkHeaderIntegrity(dataDir, apiURL string, svcs []diagnostics.ServiceState, fix, yes bool) int {
	st, have := fetchHeaderIntegrity(apiURL)
	if !have {
		return 0
	}
	problem := st.problem()
	if problem == "" {
		return 0
	}
	fail("%s (sync goes on; a header rebuild repairs it)", problem)
	if !fix || !confirm(yes, fmt.Sprintf("    Wipe %s/headers/, restart anvil services, and verify the rebuilt store reports clean and syncs?", dataDir)) {
		return 1
	}
	if err := applyHeaderIntegrityRebuild(dataDir, apiURL, svcs); err != nil {
		fmt.Printf("      ✗ %v\n", err)
		return 1
	}
	return 0
}

func applyHeaderIntegrityRebuild(dataDir, apiURL string, svcs []diagnostics.ServiceState) error {
	if restarted, err := rebuildHeaderStore(dataDir, apiURL, svcs); err != nil || !restarted {
		return err
	}
	fmt.Println("      ⏳ waiting for the rebuilt header store to report clean and sync (up to 90s)...")
	return waitHeaderIntegrityCleared(apiURL, 90*time.Second, 3*time.Second)
}

// waitHeaderIntegrityCleared verifies a header-integrity rebuild: /status no
// longer reports the problem and the height is above 0. A wiped store starts
// again at genesis, so any height above 0 shows sync has started. The
// prev-hash path's lag check cannot verify this rebuild: a store on another
// chain can sit near the tip, with a far smaller lag than a store syncing
// from genesis.
func waitHeaderIntegrityCleared(apiURL string, wait, every time.Duration) error {
	deadline := time.Now().Add(wait)
	last := "no answer from /status"
	for time.Now().Before(deadline) {
		time.Sleep(every)
		st, have := fetchHeaderIntegrity(apiURL)
		switch {
		case !have:
		case st.problem() != "":
			last = st.problem()
		case st.Headers.Height == 0:
			last = "header sync has not started"
		default:
			fmt.Printf("      ✓ rebuilt header store reports clean and is syncing (height %d)\n", st.Headers.Height)
			return nil
		}
	}
	return fmt.Errorf("rebuilt header store not verified within %s (%s) — investigate manually", wait, last)
}

// rebuildHeaderStore is steps 1 to 3a of every header rebuild: wipe the
// header store, restart the active anvil services, and wait for the API to
// answer. restarted is false when no service was active, so there is nothing
// to verify.
func rebuildHeaderStore(dataDir, apiURL string, svcs []diagnostics.ServiceState) (restarted bool, err error) {
	// Step 1: wipe on-disk header store
	if err := wipeHeadersDir(dataDir); err != nil {
		return false, fmt.Errorf("wipe %s/headers/: %w", dataDir, err)
	}
	fmt.Printf("      ✓ wiped %s/headers/\n", dataDir)

	// Step 2: restart anvil services so they drop the unlinked-inode handles
	// and start reading from the fresh (empty) header store.
	restartedAny := false
	for _, s := range svcs {
		if s.ActiveState == "active" || s.ActiveState == "activating" {
			_, fragmentPath, _ := upgradeServiceState(s.Name)
			launch, _ := classifyAnvilUnit(cliSystemdDir, s.Name, fragmentPath)
			if launch.kind == nonNodeUnit {
				continue
			}
			if err := exec.Command("systemctl", "restart", s.Name+".service").Run(); err != nil {
				return false, fmt.Errorf("restart %s: %w", s.Name, err)
			}
			fmt.Printf("      ✓ restarted %s\n", s.Name)
			restartedAny = true
		}
	}
	if !restartedAny {
		// No services were active (unusual). Record the wipe as done but
		// note the operator will need to start at least one service themselves.
		fmt.Println("      ⚠ no active anvil services to restart — start one manually to trigger resync")
		return false, nil
	}

	// Step 3a: wait for the restarted daemon to come back up. On busy
	// nodes (large wallet load, header init) this can take 10-30s after
	// `systemctl restart`. Pre-v3.0.4 we'd start polling lag immediately
	// and the entire 45s window would expire while checkHeaderSyncHealth
	// returned have=false — best-seen lag never updated from preLag and
	// we'd report "did not decrease meaningfully" even though sync hadn't
	// even been measured.
	fmt.Println("      ⏳ waiting for daemon HTTP listener to come back up...")
	apiUpDeadline := time.Now().Add(60 * time.Second)
	apiReady := false
	for time.Now().Before(apiUpDeadline) {
		time.Sleep(3 * time.Second)
		if _, _, have := checkHeaderSyncHealth(apiURL); have {
			apiReady = true
			break
		}
	}
	if !apiReady {
		return false, fmt.Errorf("post-wipe daemon never bound its HTTP listener — check journalctl -u anvil-a")
	}
	return true, nil
}
