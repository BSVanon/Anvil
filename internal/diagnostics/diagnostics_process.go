package diagnostics

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// KillOrphan sends SIGTERM to an orphan process and waits up to 5 seconds for
// it to exit. If it refuses, escalates to SIGKILL and waits another 2 seconds.
// Returns nil if the process is no longer running when the function returns.
func KillOrphan(p AnvilProcess) error {
	proc, err := os.FindProcess(p.PID)
	if err != nil {
		return fmt.Errorf("find pid %d: %w", p.PID, err)
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		if err == os.ErrProcessDone {
			return nil
		}
		return fmt.Errorf("SIGTERM pid %d: %w", p.PID, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(p.PID) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Escalate
	_ = proc.Signal(syscall.SIGKILL)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(p.PID) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("pid %d ignored both SIGTERM and SIGKILL", p.PID)
}

// BinaryVersion reads the Version constant from the binary at path by running
// `<path> version`. Returns empty string on any error.
func BinaryVersion(path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		return ""
	}
	// Expect format like "anvil vX.Y.Z" or just "X.Y.Z"
	line := strings.TrimSpace(string(out))
	for _, tok := range strings.Fields(line) {
		tok = strings.TrimPrefix(tok, "v")
		if isSemverish(tok) {
			return tok
		}
	}
	return ""
}

// pidAlive returns true if /proc/<pid> still exists. Preferred over kill -0
// because it doesn't require send permission to the target process.
func pidAlive(pid int) bool {
	_, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid)))
	return err == nil
}

// getServiceState runs `systemctl show <name>` and parses the fields we need.
func getServiceState(name string) (ServiceState, error) {
	out, err := exec.Command("systemctl", "show",
		"--property=ActiveState,SubState,NRestarts,MainPID",
		name+".service").Output()
	if err != nil {
		return ServiceState{}, err
	}
	st := ServiceState{Name: name, ActiveState: "unknown"}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			st.ActiveState = v
		case "SubState":
			st.SubState = v
		case "NRestarts":
			if n, err := strconv.Atoi(v); err == nil {
				st.NRestarts = n
			}
		case "MainPID":
			if n, err := strconv.Atoi(v); err == nil {
				st.MainPID = n
			}
		}
	}
	return st, nil
}

// isSemverish returns true for strings that look like a semver core (N.N.N).
func isSemverish(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts[:3] { // tolerate pre-release/build suffix on last
		if p == "" {
			return false
		}
		// trim any non-digit suffix (e.g. "0-rc1")
		for i, c := range p {
			if c < '0' || c > '9' {
				if i == 0 {
					return false
				}
				break
			}
		}
	}
	// require a digit in each of the first two
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	return true
}
