package certgate

// canon is the gate's one key for outpoint (canonicalOutpoint).
func canon(outpoint string) string {
	key, _ := canonicalOutpoint(outpoint)
	return key
}

// isRecorded reports whether outpoint is in g's revocation record.
func isRecorded(g *Gate, outpoint string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.revokedLocked(canon(outpoint))
}

// recordedLen is the size of g's revocation record.
func recordedLen(g *Gate) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.recordedOrder.Len()
}

// cachedOn counts g's admissions of outpoint, for every identity.
func cachedOn(g *Gate, outpoint string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.byOutpoint[canon(outpoint)])
}
