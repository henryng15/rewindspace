package main

import "testing"

// T1.5.4, engineering standards section 1: the daemon sets the soft
// memory limit of the Go runtime below its RSS ceiling (P1-FR-73), and
// logs both at start. The limit logged is the one the runtime reports
// back.
func TestMemoryLimitSet(t *testing.T) {
	e := newEnv(t)
	start(t, e)
	const ceiling, limit = 256 << 20, 192 << 20
	lines := waitLog(t, e, "daemon started", "memory_limit", float64(limit))
	if !hasLog(lines, "daemon started", "memory_limit", float64(limit)) ||
		!hasLog(lines, "daemon started", "rss_ceiling", float64(ceiling)) {
		t.Errorf("log has no startup line with rss_ceiling %d and memory_limit %d: %v", ceiling, limit, lines)
	}
}
