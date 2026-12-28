package store

// The label "changed while Rewindspace was not running" of the Timeline
// (S-19, T1.7.11).

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
)

// The gap reasons of the time the daemon did not run (from a clean stop to
// the next start, or from the last capture to the start after a crash) and
// of a reconcile scan.
const (
	GapDaemonStopped = "daemon_stopped"
	GapDaemonDown    = "daemon_down"
	GapReconcile     = "reconcile"
)

// markNotRunning sets WhileNotRunning on the actions of page whose changes
// the reconcile scan at a start of the daemon found: every version of the
// action has no_event = 1, so no change an event reported is claimed, and
// the action started between the end of a stopped or down gap and the end
// of the first reconcile gap from there (still open: no end). A start has
// no such window when the next stop or crash came before that scan, or
// when the workspace was paused or disabled in between, since that scan
// then also finds what changed meanwhile. A restore is never marked.
func (m *Meta) markNotRunning(ctx context.Context, page []TimelineAction) error {
	if len(page) == 0 {
		return nil
	}
	gaps, err := m.Gaps(ctx)
	if err != nil {
		return err
	}
	windows := notRunningWindows(gaps)
	found := map[int64]int{} // action id to its index in page
	var ids []any
	for i, a := range page {
		if a.Kind == ActionRestore || !slices.ContainsFunc(windows, func(w [2]int64) bool {
			return w[0] <= a.StartedAtMS && a.StartedAtMS <= w[1]
		}) {
			continue
		}
		found[a.ID] = i
		ids = append(ids, a.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := m.db.QueryContext(ctx, `SELECT action_id FROM versions WHERE action_id IN (?`+
		strings.Repeat(", ?", len(ids)-1)+`) GROUP BY action_id HAVING min(no_event) = 1`, ids...)
	if err != nil {
		return fmt.Errorf("read timeline: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("read timeline: %w", err)
		}
		page[found[id]].WhileNotRunning = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read timeline: %w", err)
	}
	return nil
}

// notRunningWindows returns, for each start of the daemon that
// markNotRunning can trust, the start and end of its window.
func notRunningWindows(gaps []Gap) [][2]int64 {
	end := func(g Gap) int64 {
		if g.ToMS == 0 {
			return math.MaxInt64
		}
		return g.ToMS
	}
	var downs, scans, idle []Gap
	for _, g := range gaps {
		switch g.Reason {
		case GapDaemonStopped, GapDaemonDown:
			downs = append(downs, g)
		case GapReconcile:
			scans = append(scans, g)
		case GapPaused, GapDisabled:
			idle = append(idle, g)
		}
	}
	byStart := func(a, b Gap) int { return cmp.Compare(a.FromMS, b.FromMS) }
	slices.SortFunc(downs, byStart)
	slices.SortFunc(scans, byStart)
	var out [][2]int64
	for i, d := range downs {
		if d.ToMS == 0 {
			continue
		}
		j, _ := slices.BinarySearchFunc(scans, d.ToMS, func(g Gap, at int64) int { return cmp.Compare(g.FromMS, at) })
		if j == len(scans) {
			continue
		}
		s := scans[j]
		if i+1 < len(downs) && s.FromMS >= downs[i+1].FromMS {
			continue
		}
		if slices.ContainsFunc(idle, func(p Gap) bool { return p.FromMS <= s.FromMS && end(p) > d.ToMS }) {
			continue
		}
		out = append(out, [2]int64{d.ToMS, end(s)})
	}
	return out
}
