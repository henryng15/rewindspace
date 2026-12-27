package store

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
)

// ActionKind is actions.kind, numbered in the order the schema lists the
// kinds (docs/02-architecture.md section 4.2).
type ActionKind int

// The action kinds of Phase 1. ActionManualCheckpoint holds no versions, so
// Group never returns it.
const (
	ActionTerminalCommand ActionKind = iota
	ActionGitOp
	ActionEditorSession
	ActionExternalBurst
	ActionRestore
	ActionManualCheckpoint
)

// The windows of docs/phases/phase-1-workspace-protection.md section 5.6, in
// milliseconds.
const (
	gitTailMS      = 1000
	terminalTailMS = 500
	// terminalLeadMS: a command claims changes from this long before its
	// reported start, which VS Code reports late (spike S5: up to 133 ms).
	terminalLeadMS = 250
	editorMergeMS  = 5 * 60 * 1000
	burstQuietMS   = 2000
	burstMaxMS     = 60 * 1000
)

// Change is one version to group.
type Change struct {
	VersionID, Seq int64
	Path           string // workspace-relative, '/' separators
	AtMS           int64  // when the file changed
	RestoreID      int64  // the restore that wrote the version, else 0
	EditorSave     bool   // the version is a save from VS Code
	// NoEvent: no event of its own reported the change (a scan, the
	// initial ingest, a second read), so AtMS is when it was stored.
	NoEvent bool
}

// GitOp is a run of .git changes: the times of the first and the last one.
type GitOp struct {
	FirstMS, LastMS int64
	Label           string // newest reflog line, may be empty
}

// Command is one terminal command of the shell integration events.
type Command struct {
	StartMS, EndMS int64 // EndMS 0: still running
	Line           string
	Cwd            string // workspace-relative, "." the root, "" outside or unknown
}

// Action is one group of versions. Label is unmasked: a command line is
// stored encrypted and shown through MaskCommand.
type Action struct {
	Kind                   ActionKind
	Label                  string
	StartedSeq, EndedSeq   int64
	StartedAtMS, EndedAtMS int64
	// ClosesAtMS is the end of the action's window: no change at or after
	// it can join the action. It is math.MaxInt64 while a command of it
	// runs.
	ClosesAtMS int64
	VersionIDs []int64
	// RestoreID is the restore of an ActionRestore: AddActions adds its
	// versions to the action that holds the restore's versions already.
	RestoreID int64
}

// Group puts every change into exactly one action by the rules of
// docs/phases/phase-1-workspace-protection.md section 5.6 and returns the
// actions by StartedSeq, each with its versions in time order. It only reads
// its arguments, and the caller gives the whole history around the changes:
// an action cut off at the edge of the input is not completed later.
func Group(changes []Change, gitOps []GitOp, commands []Command) []Action {
	changes = slices.Clone(changes)
	slices.SortFunc(changes, func(a, b Change) int {
		return cmp.Or(cmp.Compare(a.AtMS, b.AtMS), cmp.Compare(a.Seq, b.Seq), cmp.Compare(a.VersionID, b.VersionID))
	})
	gitOps = mergeGitOps(gitOps)

	var actions []Action
	actionOf := map[int64]int{} // version id to its action
	add := func(i int, c Change) {
		actionOf[c.VersionID] = i
		a := &actions[i]
		a.StartedSeq, a.EndedSeq = min(a.StartedSeq, c.Seq), max(a.EndedSeq, c.Seq)
		a.EndedAtMS = c.AtMS
		a.VersionIDs = append(a.VersionIDs, c.VersionID)
	}
	open := func(kind ActionKind, label string, c Change) int {
		actions = append(actions, Action{Kind: kind, Label: label, StartedSeq: c.Seq, StartedAtMS: c.AtMS})
		add(len(actions)-1, c)
		return len(actions) - 1
	}
	// Restores, git operations and commands are found again by key.
	keyed := map[string]int{}
	join := func(key string, kind ActionKind, label string, closes int64, c Change) {
		if i, ok := keyed[key]; ok {
			add(i, c)
		} else {
			keyed[key] = open(kind, label, c)
			actions[keyed[key]].ClosesAtMS = closes
		}
	}
	sessions := map[string]int{} // path to its open editor session
	burst := -1
	burstPaths := map[string]bool{} // the paths of the open burst
	// endedBy holds, for an editor session or a burst that another source
	// ended, the version of the change that ended it.
	endedBy := map[int]int64{}
	// endBurst ends the open burst when another source changed one of its
	// files, as for editor sessions below.
	endBurst := func(c Change) {
		if burstPaths[c.Path] {
			endedBy[burst] = c.VersionID
			burst = -1
			clear(burstPaths)
		}
	}

	for _, c := range changes {
		git := slices.IndexFunc(gitOps, func(op GitOp) bool {
			return op.FirstMS <= c.AtMS && c.AtMS <= op.LastMS+gitTailMS
		})
		// A command never claims a save, nor a change whose time is only
		// when it was stored.
		var cmds []int
		if c.RestoreID == 0 && git < 0 && !c.EditorSave && !c.NoEvent {
			cmds = commandsFor(commands, c)
		}
		if c.RestoreID == 0 && git < 0 && c.EditorSave {
			endBurst(c)
			if i, ok := sessions[c.Path]; ok && c.AtMS-actions[i].EndedAtMS < editorMergeMS {
				add(i, c)
			} else {
				sessions[c.Path] = open(ActionEditorSession, "", c)
			}
			continue
		}
		// Any other source changed the file, so a later save starts a new
		// session: undoing the old one must not take this change with it.
		if i, ok := sessions[c.Path]; ok {
			endedBy[i] = c.VersionID
			delete(sessions, c.Path)
		}
		if c.RestoreID != 0 || git >= 0 || len(cmds) > 0 {
			endBurst(c)
		}

		switch {
		case c.RestoreID != 0:
			// The restore's versions are known exactly: set below.
			key := fmt.Sprint("restore ", c.RestoreID)
			join(key, ActionRestore, "", 0, c)
			actions[keyed[key]].RestoreID = c.RestoreID
		case git >= 0:
			join(fmt.Sprint("git ", git), ActionGitOp, gitOps[git].Label, gitOps[git].LastMS+gitTailMS+1, c)
		case len(cmds) > 0:
			label := commands[cmds[0]].Line
			if len(cmds) > 1 {
				label = fmt.Sprintf("%d terminal commands", len(cmds))
			}
			// One command keeps its versions until the end of its tail;
			// commands combined only while all of them run.
			closes := int64(math.MaxInt64)
			for _, i := range cmds {
				if end := commands[i].EndMS; end != 0 && len(cmds) > 1 {
					closes = min(closes, end+1)
				} else if end != 0 {
					closes = end + terminalTailMS + 1
				}
			}
			join(fmt.Sprint("command ", cmds), ActionTerminalCommand, label, closes, c)
		case burst >= 0 && c.AtMS-actions[burst].EndedAtMS < burstQuietMS && c.AtMS-actions[burst].StartedAtMS < burstMaxMS:
			add(burst, c)
			burstPaths[c.Path] = true
		default:
			burst = open(ActionExternalBurst, "", c)
			clear(burstPaths)
			burstPaths[c.Path] = true
		}
	}
	for i := range actions {
		a := &actions[i]
		switch a.Kind {
		case ActionRestore:
			a.ClosesAtMS = a.EndedAtMS + 1
		case ActionEditorSession:
			a.ClosesAtMS = a.EndedAtMS + editorMergeMS
		case ActionExternalBurst:
			a.ClosesAtMS = min(a.EndedAtMS+burstQuietMS, a.StartedAtMS+burstMaxMS)
		}
	}
	// Ended by another source: no change after that one joins it, so it
	// closes with the action that ended it and is written together with
	// it. That action's window closes after the change, so a save row
	// stored late still has that window to come. An ender ended in turn
	// passes its close on, so this runs until nothing changes.
	for changed := true; changed; {
		changed = false
		for i, by := range endedBy {
			if closes := actions[actionOf[by]].ClosesAtMS; closes < actions[i].ClosesAtMS {
				actions[i].ClosesAtMS, changed = closes, true
			}
		}
	}
	slices.SortStableFunc(actions, func(a, b Action) int { return cmp.Compare(a.StartedSeq, b.StartedSeq) })
	return actions
}

// mergeGitOps returns the operations by start, those whose windows overlap
// merged into one with the label of the newest.
func mergeGitOps(ops []GitOp) []GitOp {
	ops = slices.Clone(ops)
	slices.SortFunc(ops, func(a, b GitOp) int { return cmp.Compare(a.FirstMS, b.FirstMS) })
	var out []GitOp
	for _, op := range ops {
		if n := len(out); n > 0 && op.FirstMS <= out[n-1].LastMS+gitTailMS {
			last := &out[n-1]
			if op.Label != "" && (op.LastMS >= last.LastMS || last.Label == "") {
				last.Label = op.Label
			}
			last.LastMS = max(last.LastMS, op.LastMS)
			continue
		}
		out = append(out, op)
	}
	return out
}

// commandsFor returns the indexes of the commands c belongs to, among those
// whose cwd holds its path (a cwd "" holds none): every one running at
// c.AtMS when two or more are, else the one whose window holds it,
// preferring the running one, then the one that ended last. A command's
// window is its start less terminalLeadMS to its end plus terminalTailMS,
// and it counts as running from the start of that lead, except while
// another running command ended before its reported start: the shell ran
// it after that one, so the change is that one's.
func commandsFor(commands []Command, c Change) []int {
	end := func(i int) int64 {
		if commands[i].EndMS == 0 {
			return math.MaxInt64
		}
		return commands[i].EndMS
	}
	var running, window []int
	for i, cmd := range commands {
		if c.AtMS < cmd.StartMS-terminalLeadMS || (c.AtMS > end(i) && c.AtMS-end(i) > terminalTailMS) {
			continue
		}
		if cmd.Cwd != "." && (cmd.Cwd == "" || !strings.HasPrefix(c.Path, cmd.Cwd+"/")) {
			continue
		}
		window = append(window, i)
		if c.AtMS <= end(i) {
			running = append(running, i)
		}
	}
	// A command whose reported start comes after the end of a running one
	// is dropped. The one that ends first stays, so one still runs.
	firstEnd := int64(math.MaxInt64)
	for _, i := range running {
		firstEnd = min(firstEnd, end(i))
	}
	after := func(i int) bool { return commands[i].StartMS > firstEnd }
	window = slices.DeleteFunc(window, after)
	running = slices.DeleteFunc(running, after)
	if len(running) > 1 || len(window) == 0 {
		return running
	}
	// A running command has the latest end of all.
	return []int{slices.MaxFunc(window, func(a, b int) int { return cmp.Compare(end(a), end(b)) })}
}
