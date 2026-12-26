package store

// Timeline queries (T1.3.6): the actions rows, newest first, one page at a
// time, with the counts of each action (docs/phases/
// phase-1-workspace-protection.md section 5.6, "Timeline queries").

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// actionKindNames are the names of the action kinds, in the order of
// actions.kind (docs/02-architecture.md section 4.2).
var actionKindNames = [...]string{
	"terminal_command", "git_op", "editor_session", "external_burst", "restore",
	"manual_checkpoint", "agent_session", "agent_turn", "tool_call",
}

// String returns the protocol name of k.
func (k ActionKind) String() string {
	if k >= 0 && int(k) < len(actionKindNames) {
		return actionKindNames[k]
	}
	return fmt.Sprintf("ActionKind(%d)", int(k))
}

// ParseActionKind returns the kind named s. ok is false for an unknown name.
func ParseActionKind(s string) (k ActionKind, ok bool) {
	i := slices.Index(actionKindNames[:], s)
	return ActionKind(max(i, 0)), i >= 0
}

// TimelineQuery selects a page of actions.
type TimelineQuery struct {
	Before int64 // only actions with started_seq < Before
	Limit  int   // at most this many actions; more than 0
	// Path keeps the actions with a version of a path that matches this
	// SQLite GLOB pattern; "" keeps all.
	Path  string
	Kinds []ActionKind // empty keeps all
	// SinceMS and UntilMS keep the actions with started_at_ms in [SinceMS,
	// UntilMS); UntilMS 0 has no upper bound.
	SinceMS, UntilMS int64
}

// TimelineAction is an actions row with the counts of its versions.
type TimelineAction struct {
	ID                     int64
	Kind                   ActionKind
	Label                  string // as stored (not encrypted until T1.3.7); the caller masks it
	StartedSeq, EndedSeq   int64  // EndedSeq 0 while open
	StartedAtMS, EndedAtMS int64  // EndedAtMS 0 while open
	// Files counts the paths with a version in the action; Path is the one
	// path when Files is 1.
	Files int64
	Path  string
	// Created, Modified and Deleted compare each path's state before the
	// action with its newest version in the action.
	Created, Modified, Deleted int64
	BytesChanged               int64
	// Paused: started_at_ms is inside a gap with reason "paused".
	Paused bool
}

// Timeline returns the actions that match q, by started_seq then id, newest
// first, and next, the Before of the next page: the started_seq of the last
// action of the page, 0 when there is no next page. The
// actions that share a started_seq are never split across pages: when they
// would cross the end of the page they start the next one, and when they
// alone are more than q.Limit the page holds all of them.
func (m *Meta) Timeline(ctx context.Context, q TimelineQuery) (page []TimelineAction, next int64, err error) {
	if q.Limit <= 0 {
		return nil, 0, fmt.Errorf("timeline: limit %d", q.Limit)
	}
	where, args := []string{"a.started_seq < ?"}, []any{q.Before}
	if len(q.Kinds) > 0 {
		where = append(where, "a.kind IN (?"+strings.Repeat(", ?", len(q.Kinds)-1)+")")
		for _, k := range q.Kinds {
			args = append(args, int64(k))
		}
	}
	if q.SinceMS != 0 {
		where, args = append(where, "a.started_at_ms >= ?"), append(args, q.SinceMS)
	}
	if q.UntilMS != 0 {
		where, args = append(where, "a.started_at_ms < ?"), append(args, q.UntilMS)
	}
	if q.Path != "" {
		where = append(where, `EXISTS (SELECT 1 FROM versions fv JOIN paths fp ON fp.id = fv.path_id
			WHERE fv.action_id = a.id AND fp.rel_path GLOB ?)`)
		args = append(args, q.Path)
	}
	page, err = m.timelinePage(ctx, strings.Join(where, " AND "), append(args, q.Limit+1))
	if err != nil || len(page) <= q.Limit {
		return page, 0, err
	}
	// One more than a page: the page ends before the started_seq of the
	// action after it, so the next page starts with all that share it.
	s := page[q.Limit].StartedSeq
	page = slices.DeleteFunc(page, func(a TimelineAction) bool { return a.StartedSeq == s })
	if len(page) > 0 {
		return page, page[len(page)-1].StartedSeq, nil
	}
	// The actions of one started_seq fill more than the page: all of them.
	where[0], args[0] = "a.started_seq = ?", s
	page, err = m.timelinePage(ctx, strings.Join(where, " AND "), append(args, -1))
	if err != nil {
		return nil, 0, err
	}
	return page, s, nil
}

// timelineQuery reads the actions rows of the page with the counts of
// their versions in one statement, so one snapshot. Each path of an action
// is counted by its newest version in the action, "after", and its newest
// version from before the action started, "before". A path whose earlier
// rows GC removed (first seen before the action, no row before it) existed
// before: GC keeps the newest tombstone of a deleted path (T1.5.8). That
// holds for actions within retention; for an older action the tombstone
// just before it can be gone, so a file it recreated counts as modified
// (phase 1 section 5.6, "Timeline queries"). A missed marker counts as an
// existing file whose content is not known.
const timelineQuery = `
WITH page AS MATERIALIZED (
	SELECT a.id, a.kind, a.label, a.started_seq, a.ended_seq, a.started_at_ms, a.ended_at_ms FROM actions a
	WHERE %s ORDER BY a.started_seq DESC, a.id DESC LIMIT ?
), last AS MATERIALIZED (
	SELECT v.action_id AS aid, v.path_id AS pid, max(v.seq) AS seq, v.kind AS kind, v.size AS size
	FROM versions v WHERE v.action_id IN (SELECT id FROM page) GROUP BY v.action_id, v.path_id
), files AS (
	SELECT l.aid, l.pid, p.rel_path AS rel, l.size AS after_size, b.size AS before_size, l.kind IN (0, 2, 3) AS after,
		CASE WHEN b.id IS NULL THEN p.first_seen_seq < pg.started_seq ELSE b.kind IN (0, 2, 3) END AS before
	FROM last l JOIN page pg ON pg.id = l.aid JOIN paths p ON p.id = l.pid
	LEFT JOIN versions b ON b.id = (SELECT id FROM versions WHERE path_id = l.pid AND seq < pg.started_seq
		ORDER BY seq DESC LIMIT 1)
)
SELECT pg.id, pg.kind, coalesce(pg.label, ''), pg.started_seq, coalesce(pg.ended_seq, 0), pg.started_at_ms,
	coalesce(pg.ended_at_ms, 0),
	count(f.pid),
	CASE WHEN count(f.pid) = 1 THEN min(f.rel) ELSE '' END,
	coalesce(sum(NOT f.before AND f.after), 0),
	coalesce(sum(f.before AND f.after), 0),
	coalesce(sum(f.before AND NOT f.after), 0),
	coalesce(sum(CASE WHEN f.after THEN coalesce(f.after_size, 0) WHEN f.before THEN coalesce(f.before_size, 0) ELSE 0 END), 0),
	EXISTS (SELECT 1 FROM gaps g WHERE g.reason = 'paused' AND g.from_ms <= pg.started_at_ms
		AND (g.to_ms IS NULL OR pg.started_at_ms < g.to_ms))
FROM page pg LEFT JOIN files f ON f.aid = pg.id
GROUP BY pg.id ORDER BY pg.started_seq DESC, pg.id DESC`

// timelinePage runs timelineQuery with where as the filter of the actions
// rows; the last argument is the LIMIT.
func (m *Meta) timelinePage(ctx context.Context, where string, args []any) ([]TimelineAction, error) {
	rows, err := m.db.QueryContext(ctx, fmt.Sprintf(timelineQuery, where), args...)
	if err != nil {
		return nil, fmt.Errorf("read timeline: %w", err)
	}
	defer rows.Close()
	var page []TimelineAction
	for rows.Next() {
		var a TimelineAction
		if err := rows.Scan(&a.ID, &a.Kind, &a.Label, &a.StartedSeq, &a.EndedSeq, &a.StartedAtMS, &a.EndedAtMS,
			&a.Files, &a.Path, &a.Created, &a.Modified, &a.Deleted, &a.BytesChanged, &a.Paused); err != nil {
			return nil, fmt.Errorf("read timeline: %w", err)
		}
		if a.Kind < 0 || int(a.Kind) >= len(actionKindNames) {
			return nil, fmt.Errorf("read timeline: actions row %d has unknown kind %d", a.ID, int(a.Kind))
		}
		page = append(page, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read timeline: %w", err)
	}
	return page, nil
}
