package daemon

// This file is events.ingest (T1.3.1): the editor saves, terminal commands
// and Git state changes the extension saw, stored as events rows with
// encrypted payloads (docs/phases/phase-1-workspace-protection.md section
// 5.6, "Event sources"). A command line never reaches the log, and no
// error message quotes one.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// ingestEvents is events.ingest. A call that breaks a rule is refused
// whole and stores nothing. A paused workspace takes events too: they hold
// no workspace content, and an action taken while paused keeps its command
// (docs/01-protection-guarantees.md section 7).
func (r *registry) ingestEvents(_ context.Context, p proto.EventsIngestParams) (proto.EventsIngestResult, *rpcError) {
	var none proto.EventsIngestResult
	events, err := eventRows(p, time.Now().UnixMilli())
	if err != nil {
		return none, invalidParams(err)
	}
	// Outside r.mu: the open in resolveRoot can block on a folder macOS
	// protects, on every batch (T1.10.5).
	root, rerr := resolveRoot(p.Root)
	if rerr != nil {
		return none, rerr
	}

	r.mu.Lock()
	id := r.roots[root]
	c := r.captures[id]
	if c != nil {
		c.barriers.Add(1) // stop waits for it before it closes the store
	}
	r.mu.Unlock()
	switch {
	case id == "":
		return none, invalidParams(fmt.Errorf("%s is not a protected folder", root))
	case c == nil:
		return none, internalError(errors.New("no capture runs for the workspace"))
	}
	defer c.barriers.Done()

	if p.Dropped > 0 {
		c.log.Warn("the extension dropped events: its queue was full", "dropped", p.Dropped)
	}
	if len(events) == 0 {
		return none, nil
	}
	// The rows take the workspace sequence in the order the events
	// happened.
	slices.SortStableFunc(events, func(a, b store.Event) int { return cmp.Compare(a.AtMS, b.AtMS) })
	for i := range events {
		events[i].Seq = c.seq.Add(1)
	}
	if err := c.meta.AddEvents(c.ctx, c.payload, events); err != nil {
		c.log.Error("cannot store events", "count", len(events), "err", err)
		return none, internalError(err)
	}
	return none, nil
}

// eventRows checks every event of p against the rules of section 5.6 and
// returns their rows, without a seq.
func eventRows(p proto.EventsIngestParams, nowMS int64) ([]store.Event, error) {
	n := len(p.Saves) + len(p.Commands) + len(p.Git)
	if n > proto.EventsMaxPerCall {
		return nil, fmt.Errorf("%d events, more than %d", n, proto.EventsMaxPerCall)
	}
	if p.Dropped < 0 {
		return nil, errors.New("dropped must not be negative")
	}
	when := func(what string, ms int64) error {
		if ms <= 0 {
			return fmt.Errorf("%s %d is not a time", what, ms)
		}
		return nil
	}
	// A time later than the allowance, as after the wall clock stepped
	// back while the event waited in the extension's queue, becomes the
	// end of the allowance: the call is not refused for it. The clamp is
	// monotonic, so it keeps the order of the times of a call, and a
	// command's end stays not before its start.
	clamp := func(ms int64) int64 { return min(ms, nowMS+proto.EventsMaxFutureMS) }
	rows := make([]store.Event, 0, n)
	for i, s := range p.Saves {
		s.AtMS = clamp(s.AtMS)
		if err := cmp.Or(when("at_ms", s.AtMS), relPath("path", s.Path, false)); err != nil {
			return nil, fmt.Errorf("saves[%d]: %w", i, err)
		}
		rows = append(rows, store.Event{Source: store.SourceEditor, AtMS: s.AtMS, Data: store.EventData{Path: s.Path}})
	}
	for i, c := range p.Commands {
		c.StartMS = clamp(c.StartMS)
		if c.EndMS != 0 {
			c.EndMS = clamp(c.EndMS)
		}
		if err := checkCommand(c, when); err != nil {
			return nil, fmt.Errorf("commands[%d]: %w", i, err)
		}
		at := c.StartMS
		if c.EndMS != 0 {
			at = c.EndMS
		}
		rows = append(rows, store.Event{Source: store.SourceTerminal, AtMS: at, Data: store.EventData{
			CommandID: c.ID, Line: c.Line, Cwd: c.Cwd, StartMS: c.StartMS, EndMS: c.EndMS, ExitCode: c.ExitCode}})
	}
	for i, g := range p.Git {
		g.AtMS = clamp(g.AtMS)
		if err := checkGit(g, when); err != nil {
			return nil, fmt.Errorf("git[%d]: %w", i, err)
		}
		rows = append(rows, store.Event{Source: store.SourceGit, AtMS: g.AtMS, Data: store.EventData{
			Repo: g.Repo, Branch: g.Branch, Commit: g.Commit}})
	}
	return rows, nil
}

func checkCommand(c proto.TerminalCommandEvent, when func(string, int64) error) error {
	if c.ID == "" || len(c.ID) > proto.EventsMaxIDBytes || strings.Trim(c.ID, idChars) != "" {
		return fmt.Errorf("id must be 1 to %d of the characters %s", proto.EventsMaxIDBytes, idChars)
	}
	// Only the length: the line is never quoted back.
	if len(c.Line) > proto.EventsMaxLineBytes {
		return fmt.Errorf("line is %d bytes, more than %d", len(c.Line), proto.EventsMaxLineBytes)
	}
	if err := cmp.Or(relPath("cwd", c.Cwd, true), when("start_ms", c.StartMS)); err != nil {
		return err
	}
	if c.EndMS == 0 {
		if c.ExitCode != nil {
			return errors.New("exit_code without end_ms")
		}
		return nil
	}
	if c.EndMS < c.StartMS {
		return errors.New("end_ms is before start_ms")
	}
	return nil
}

func checkGit(g proto.GitStateEvent, when func(string, int64) error) error {
	if err := cmp.Or(when("at_ms", g.AtMS), relPath("repo", g.Repo, true)); err != nil {
		return err
	}
	if len(g.Branch) > proto.EventsMaxBranchBytes || strings.ContainsRune(g.Branch, 0) {
		return fmt.Errorf("branch must be at most %d bytes, with no NUL", proto.EventsMaxBranchBytes)
	}
	if g.Commit != "" && (len(g.Commit) != 40 && len(g.Commit) != 64 || strings.Trim(g.Commit, "0123456789abcdef") != "") {
		return errors.New("commit must be empty or 40 or 64 lowercase hex digits")
	}
	return nil
}

// idChars are the characters of a command id.
const idChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"

// relPath checks a workspace-relative path: clean, with '/' separators,
// not absolute, not leaving the root, valid UTF-8 without NUL, at most
// EventsMaxPathBytes. With orRoot, "." (the root) and "" (outside the root
// or unknown) are allowed too. The path is not quoted back.
func relPath(what, p string, orRoot bool) error {
	switch {
	case len(p) > proto.EventsMaxPathBytes:
		return fmt.Errorf("%s is %d bytes, more than %d", what, len(p), proto.EventsMaxPathBytes)
	case orRoot && (p == "" || p == "."):
		return nil
	case p == "" || p == "." || !utf8.ValidString(p) || strings.ContainsRune(p, 0) ||
		path.IsAbs(p) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("%s is not a clean path inside the root", what)
	}
	return nil
}
