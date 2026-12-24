package main

import (
	"os/user"
	"strconv"

	"github.com/BSVanon/Anvil/internal/diagnostics"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// rootDoctorDeps is what root's doctor observation reads. Each field is the
// probe the text doctor already calls, behind a seam so tests run without
// root, systemd or /proc.
type rootDoctorDeps struct {
	auto           autoUpdateDeps
	scope          updatepolicy.RootScope // the trusted tree the per-node files are written in
	observationDir string                 // where the per-node files go
	findOrphans    func() ([]diagnostics.AnvilProcess, error)
	services       func() ([]diagnostics.ServiceState, error)
	privateTmp     func(service string) bool
	serviceStatus  func(service string) string
	binaryVersion  func() string
	runningVersion func(apiURL string) string // the version the node's daemon reports, "" when it does not answer
	daemonUser     func(string) (*user.User, error)
	daemonGroup    func(string) (*user.Group, error)
}

func productionRootDoctorDeps() rootDoctorDeps {
	return productionRootDoctorDepsWith(autoUpdateDepsProvider())
}

// productionRootDoctorDepsWith is the production probes around auto, for a
// caller that already holds its automatic-update deps.
func productionRootDoctorDepsWith(auto autoUpdateDeps) rootDoctorDeps {
	return rootDoctorDeps{
		auto:           auto,
		scope:          updatepolicy.SystemRootScope,
		observationDir: doctor.RootObservationDir,
		findOrphans:    diagnostics.FindOrphans,
		services:       func() ([]diagnostics.ServiceState, error) { return enumerateUpgradeServices(false) },
		privateTmp:     needsPrivateTmpDropin,
		serviceStatus:  serviceStatus,
		binaryVersion:  func() string { return diagnostics.BinaryVersion(diagnostics.AnvilBinaryPath) },
		runningVersion: doctorRunningVersion,
		daemonUser:     func(name string) (*user.User, error) { return lookupDoctorDaemonUser(name) },
		daemonGroup:    func(name string) (*user.Group, error) { return lookupDoctorDaemonGroup(name) },
	}
}

// rootDoctorNode is one node as its unit file names it.
type rootDoctorNode struct {
	Service    string // the unit name without ".service"
	ConfigPath string // exactly as ExecStart names it
	DataDir    string
	APIURL     string // the node's own local API; "" when its config could not be read
}

// rootDoctorBox is the part of an observation that is the same for every
// node on the box. It is taken once per run.
type rootDoctorBox struct {
	automatic   []doctor.Result
	orphans     doctor.Result
	onDisk      string // the installed binary's version
	services    []diagnostics.ServiceState
	servicesErr error
}

// rootAutomaticCheckIDs maps the text doctor's automatic-update checks to
// their rows. The desired-state and trusted-key checks are daemon rows, and
// remediation is never observed.
var rootAutomaticCheckIDs = map[string]string{
	"automatic-update units":          "automatic_update.units",
	"automatic-update observation":    "automatic_update.observation",
	"automatic-update generation":     "automatic_update.generation",
	"automatic-update node agreement": "automatic_update.node_agreement",
	"automatic-update drop-ins":       "automatic_update.drop_ins",
}

var rootAutomaticOrder = []string{
	"automatic_update.units", "automatic_update.observation", "automatic_update.generation",
	"automatic_update.node_agreement", "automatic_update.drop_ins",
}

func observeRootDoctorBox(deps rootDoctorDeps) rootDoctorBox {
	box := rootDoctorBox{automatic: rootAutomaticResults(doctorAutomaticUpdateReportFrom(deps.auto, false))}
	orphans, err := deps.findOrphans()
	box.orphans = doctor.Result{ID: "process.orphan", Status: doctor.StatusOK, Summary: "no orphan node process is running"}
	switch {
	case err != nil:
		box.orphans.Status, box.orphans.Code, box.orphans.Summary = doctor.StatusWarn, doctor.CodeUnavailable, "the orphan process scan failed"
	case len(orphans) > 0:
		box.orphans.Status, box.orphans.Summary = doctor.StatusFail, "an orphan node process is running"
	}
	box.onDisk = deps.binaryVersion()
	box.services, box.servicesErr = deps.services()
	return box
}

// rootAutomaticResults turns the checks into one row per ID, the worst status
// winning: a healthy check is ok, a notice is a warning, anything else fails.
func rootAutomaticResults(checks []doctorAutoCheck) []doctor.Result {
	rank := map[doctor.Status]int{doctor.StatusOK: 1, doctor.StatusWarn: 2, doctor.StatusFail: 3}
	worst := make(map[string]doctor.Status)
	for _, check := range checks {
		id, observed := rootAutomaticCheckIDs[check.Name]
		if !observed {
			continue
		}
		status := doctor.StatusFail
		if check.Healthy {
			status = doctor.StatusOK
		} else if check.Notice {
			status = doctor.StatusWarn
		}
		if rank[status] > rank[worst[id]] {
			worst[id] = status
		}
	}
	results := make([]doctor.Result, 0, len(rootAutomaticOrder))
	for _, id := range rootAutomaticOrder {
		status, seen := worst[id]
		switch {
		case seen:
			results = append(results, doctor.Result{ID: id, Status: status})
		case id == "automatic_update.drop_ins":
			// The text doctor prints the drop-ins line only when there are some.
			results = append(results, doctor.Result{ID: id, Status: doctor.StatusOK, Summary: "systemd applies no drop-in to these units"})
		default:
			// The generation is not judged before the first scheduled run.
			results = append(results, doctor.Result{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable})
		}
	}
	return results
}

// rootDoctorResults returns the 12 root-observed rows for one node.
func rootDoctorResults(deps rootDoctorDeps, box rootDoctorBox, node rootDoctorNode) []doctor.Result {
	unit := map[string]any{"unit": node.Service + ".service"}
	results := append([]doctor.Result(nil), box.automatic...)
	running := ""
	if node.APIURL != "" {
		// Root asks the node's own daemon, which runs as the owner of the
		// node's data directory: trust that user for this node's probe only
		// (never an arbitrary uid), as the operator CLIs do for the node they
		// load, and leave the directory the CLI remembered as it was.
		withOperatorDataDir(node.DataDir, func() { running = deps.runningVersion(node.APIURL) })
	}
	binary := doctor.Result{ID: "binary.version_match", Status: binaryVersionStatus(box.onDisk, running), Fields: unit}
	results = append(results, binary, box.orphans,
		rootConfigSecretResult(deps, node.ConfigPath),
		rootDataDirPrivateResult(deps, node.DataDir),
		doctor.Result{ID: "systemd.service_active", Status: serviceActiveStatus(deps.serviceStatus(node.Service)), Fields: unit},
		rootCrashLoopResult(box, node.Service, unit),
	)
	privateTmp := doctor.Result{ID: "systemd.private_tmp", Status: doctor.StatusOK, Fields: unit}
	if deps.privateTmp(node.Service) {
		privateTmp.Status = doctor.StatusFail
	}
	return append(results, privateTmp)
}

func rootCrashLoopResult(box rootDoctorBox, service string, unit map[string]any) doctor.Result {
	result := doctor.Result{ID: "systemd.crash_loop", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable, Fields: unit}
	if box.servicesErr != nil {
		result.Status = doctor.StatusWarn
		return result
	}
	for _, state := range box.services {
		if state.Name != service {
			continue
		}
		result.Status, result.Code = doctor.StatusOK, ""
		if diagnostics.IsCrashLooping(state) {
			result.Status = doctor.StatusFail
		}
	}
	return result
}

func rootConfigSecretResult(deps rootDoctorDeps, configPath string) doctor.Result {
	gid := -1
	if group, err := deps.daemonGroup("anvil"); err == nil {
		if parsed, err := strconv.Atoi(group.Gid); err == nil {
			gid = parsed
		}
	}
	state, err := inspectConfigSecretFile(configPath, gid)
	switch {
	case err != nil:
		return doctor.Result{ID: "config.file_secret", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable}
	case state.Exposed:
		return doctor.Result{ID: "config.file_secret", Status: doctor.StatusFail, Summary: "the node config file sets a secret other accounts can read"}
	}
	return doctor.Result{ID: "config.file_secret", Status: doctor.StatusOK, Summary: "the node config file holds no secret other accounts can read"}
}

func rootDataDirPrivateResult(deps rootDoctorDeps, dataDir string) doctor.Result {
	unavailable := doctor.Result{ID: "data_dir.private", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable}
	account, err := deps.daemonUser("anvil")
	if err != nil {
		return unavailable
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return unavailable
	}
	report, err := privateDataDirs(dataDir, uid, false, doctorChildMask)
	if err != nil {
		return unavailable
	}
	return doctor.Result{ID: "data_dir.private", Status: dataDirPrivacyStatus(report)}
}

// dataDirPrivacyStatus is the one status of the text doctor's data-directory
// privacy lines: any directory it could not inspect, or that other accounts
// can read, fails; a root owned by another account is a warning.
func dataDirPrivacyStatus(report dataDirReport) doctor.Status {
	switch {
	case len(report.Failed) > 0 || len(report.Changed) > 0:
		return doctor.StatusFail
	case report.RootForeign:
		return doctor.StatusWarn
	}
	return doctor.StatusOK
}

// serviceActiveStatus is the text doctor's reading of `systemctl is-active`.
func serviceActiveStatus(status string) doctor.Status {
	switch status {
	case "active":
		return doctor.StatusOK
	case "inactive", "failed":
		return doctor.StatusFail
	}
	return doctor.StatusWarn
}

// binaryVersionStatus compares the installed binary with the version the
// node's daemon reports; an unreadable installed version, or a daemon that
// does not answer, is not judged.
func binaryVersionStatus(onDisk, running string) doctor.Status {
	switch {
	case onDisk == "" || running == "":
		return doctor.StatusSkipped
	case onDisk != running:
		return doctor.StatusFail
	}
	return doctor.StatusOK
}
