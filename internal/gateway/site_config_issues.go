package gateway

import (
	"container/list"
	"slices"
	"sync"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const siteConfigIssueHosts = 256

type SiteConfigDiagnostic struct {
	Host string
	SiteConfigIssue
}

type siteConfigObservation struct {
	host, version         string
	entryKind, entryValue string
	done                  bool
	issues                []SiteConfigIssue
}

type siteConfigIssues struct {
	mu    sync.Mutex
	hosts map[string]*list.Element
	order list.List
}

// observeSiteConfig keys the host's observation by its map version and admitting entry.
func (sh *SiteHandler) observeSiteConfig(host, version string, entry sitesfile.Entry) *siteConfigObservation {
	if sh.siteConfigs == nil || host == "" {
		return nil
	}
	r := &sh.siteConfigIssues
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.hosts[host]; current != nil {
		observation := current.Value.(*siteConfigObservation)
		if observation.version == version && observation.entryKind == entry.Kind && observation.entryValue == entry.Value {
			return observation
		}
		r.order.Remove(current)
	} else if len(r.hosts) == siteConfigIssueHosts {
		oldest := r.order.Back()
		delete(r.hosts, oldest.Value.(*siteConfigObservation).host)
		r.order.Remove(oldest)
	}
	if r.hosts == nil {
		r.hosts = make(map[string]*list.Element)
	}
	observation := &siteConfigObservation{host: host, version: version, entryKind: entry.Kind, entryValue: entry.Value}
	r.hosts[host] = r.order.PushFront(observation)
	return observation
}

func (r *siteConfigIssues) finish(observation *siteConfigObservation, issues []SiteConfigIssue) {
	if observation == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.hosts[observation.host]; current != nil && current.Value == observation && !observation.done {
		observation.issues = slices.Clone(issues)
		observation.done = true
	}
}

// SiteConfigDiagnostics reports one issue per host and any inventory faults.
func (sh *SiteHandler) SiteConfigDiagnostics() []SiteConfigDiagnostic {
	if sh.siteConfigs == nil {
		return nil
	}
	var diagnostics []SiteConfigDiagnostic
	for _, issue := range sh.siteConfigInventory.Issues() {
		diagnostics = append(diagnostics, SiteConfigDiagnostic{SiteConfigIssue: issue})
	}
	r := &sh.siteConfigIssues
	r.mu.Lock()
	defer r.mu.Unlock()
	for e := r.order.Front(); e != nil; e = e.Next() {
		observation := e.Value.(*siteConfigObservation)
		if len(observation.issues) != 0 {
			diagnostics = append(diagnostics, SiteConfigDiagnostic{Host: observation.host, SiteConfigIssue: observation.issues[0]})
		}
	}
	slices.SortStableFunc(diagnostics, func(a, b SiteConfigDiagnostic) int {
		if a.Host < b.Host {
			return -1
		}
		if a.Host > b.Host {
			return 1
		}
		return 0
	})
	return diagnostics
}
