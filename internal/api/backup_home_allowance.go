package api

import (
	"net/http"
	"sync"
	"time"
)

const (
	backupHomeOwnerWindow           = time.Hour
	backupHomeOwnerClientCacheLimit = 1024
	backupHomeOwnerClientIdleExpiry = time.Hour
)

type backupHomeOwnerAllowance struct {
	mu         sync.Mutex
	limit      int
	trustProxy bool
	trustHops  int
	clients    map[string]map[string]time.Time
	now        func() time.Time
}

func newBackupHomeOwnerAllowance(limit int, trustProxy bool, trustHops int) *backupHomeOwnerAllowance {
	if trustHops < 1 {
		trustHops = 1
	}
	return &backupHomeOwnerAllowance{
		limit: limit, trustProxy: trustProxy, trustHops: trustHops,
		clients: make(map[string]map[string]time.Time),
	}
}

func (s *Server) bindBackupHomeOwnerAllowance(cfg ServerConfig) {
	if cfg.MessagingPolicy.BackupHomeNewOwnersPerHour > 0 {
		s.backupHomeOwners = newBackupHomeOwnerAllowance(
			cfg.MessagingPolicy.BackupHomeNewOwnersPerHour, cfg.TrustProxy, cfg.TrustProxyHops,
		)
	}
}

func (a *backupHomeOwnerAllowance) reserve(r *http.Request, owner string) (string, bool, time.Duration) {
	if a == nil || a.limit < 1 {
		return "", false, 0
	}
	client := rateLimitKey(clientIP(r, a.trustProxy, a.trustHops))
	now := time.Now()
	if a.now != nil {
		now = a.now()
	}
	cutoff := now.Add(-backupHomeOwnerWindow)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneClientsLocked(now)
	owners := a.clients[client]
	if owners == nil {
		for len(a.clients) >= backupHomeOwnerClientCacheLimit {
			a.evictOldestClientLocked()
		}
		owners = make(map[string]time.Time)
		a.clients[client] = owners
	}
	var oldest time.Time
	for identity, admittedAt := range owners {
		if !admittedAt.After(cutoff) {
			delete(owners, identity)
			continue
		}
		if oldest.IsZero() || admittedAt.Before(oldest) {
			oldest = admittedAt
		}
	}
	if _, alreadyReserved := owners[owner]; alreadyReserved {
		owners[owner] = now
		return client, false, 0
	}
	if len(owners) >= a.limit {
		return client, false, oldest.Add(backupHomeOwnerWindow).Sub(now)
	}
	owners[owner] = now
	return client, true, 0
}

func (a *backupHomeOwnerAllowance) pruneClientsLocked(now time.Time) {
	cutoff := now.Add(-backupHomeOwnerClientIdleExpiry)
	for client, owners := range a.clients {
		for owner, admittedAt := range owners {
			if !admittedAt.After(cutoff) {
				delete(owners, owner)
			}
		}
		if len(owners) == 0 {
			delete(a.clients, client)
		}
	}
}

func (a *backupHomeOwnerAllowance) evictOldestClientLocked() {
	oldestClient := ""
	var oldest time.Time
	for client, owners := range a.clients {
		var latest time.Time
		for _, admittedAt := range owners {
			if admittedAt.After(latest) {
				latest = admittedAt
			}
		}
		if oldestClient == "" || latest.Before(oldest) {
			oldestClient, oldest = client, latest
		}
	}
	delete(a.clients, oldestClient)
}

func (a *backupHomeOwnerAllowance) rollback(client, owner string) {
	if a == nil || client == "" {
		return
	}
	a.mu.Lock()
	if owners := a.clients[client]; owners != nil {
		delete(owners, owner)
		if len(owners) == 0 {
			delete(a.clients, client)
		}
	}
	a.mu.Unlock()
}
