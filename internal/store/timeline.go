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
	VersionIDs             []int64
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
	add := func(i int, c Change) {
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
	join := func(key string, kind ActionKind, label string, c Change) {
		if i, ok := keyed[key]; ok {
			add(i, c)
		} else {
			keyed[key] = open(kind, label, c)
		}
	}
	sessions := map[string]int{} // path to its open editor session
	burst := -1
	burstPaths := map[string]bool{} // the paths of the open burst
	// endBurst ends the open burst when another source changed one of its
	// files, as for editor sessions below.
	endBurst := func(path string) {
		if burstPaths[path] {
			burst = -1
			clear(burstPaths)
		}
	}

	for _, c := range changes {
		git := slices.IndexFunc(gitOps, func(op GitOp) bool {
			return op.FirstMS <= c.AtMS && c.AtMS <= op.LastMS+gitTailMS
		})
		var cmds []int
		if c.RestoreID == 0 && git < 0 {
			cmds = commandsFor(commands, c)
		}
		if c.RestoreID == 0 && git < 0 && len(cmds) == 0 && c.EditorSave {
			endBurst(c.Path)
			if i, ok := sessions[c.Path]; ok && c.AtMS-actions[i].EndedAtMS < editorMergeMS {
				add(i, c)
			} else {
				sessions[c.Path] = open(ActionEditorSession, "", c)
			}
			continue
		}
		// Any other source changed the file, so a later save starts a new
		// session: undoing the old one must not take this change with it.
		delete(sessions, c.Path)
		if c.RestoreID != 0 || git >= 0 || len(cmds) > 0 {
			endBurst(c.Path)
		}

		switch {
		case c.RestoreID != 0:
			join(fmt.Sprint("restore ", c.RestoreID), ActionRestore, "", c)
		case git >= 0:
			join(fmt.Sprint("git ", git), ActionGitOp, gitOps[git].Label, c)
		case len(cmds) > 0:
			label := commands[cmds[0]].Line
			if len(cmds) > 1 {
				label = fmt.Sprintf("%d terminal commands", len(cmds))
			}
			join(fmt.Sprint("command ", cmds), ActionTerminalCommand, label, c)
		case burst >= 0 && c.AtMS-actions[burst].EndedAtMS < burstQuietMS && c.AtMS-actions[burst].StartedAtMS < burstMaxMS:
			add(burst, c)
			burstPaths[c.Path] = true
		default:
			burst = open(ActionExternalBurst, "", c)
			clear(burstPaths)
			burstPaths[c.Path] = true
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

// commandsFor returns the indexes of the commands c belongs to: every command
// running at c.AtMS when two or more are, else the one whose window holds it,
// preferring a cwd that holds the path, then the running one, then the one
// that ended last.
func commandsFor(commands []Command, c Change) []int {
	end := func(i int) int64 {
		if commands[i].EndMS == 0 {
			return math.MaxInt64
		}
		return commands[i].EndMS
	}
	var running, window []int
	for i, cmd := range commands {
		if c.AtMS < cmd.StartMS || (c.AtMS > end(i) && c.AtMS-end(i) > terminalTailMS) {
			continue
		}
		window = append(window, i)
		if c.AtMS <= end(i) {
			running = append(running, i)
		}
	}
	if len(running) > 1 || len(window) == 0 {
		return running
	}
	under := slices.DeleteFunc(slices.Clone(window), func(i int) bool {
		cwd := commands[i].Cwd
		return cwd != "." && (cwd == "" || !strings.HasPrefix(c.Path, cwd+"/"))
	})
	if len(under) > 0 {
		window = under
	}
	// A running command has the latest end of all.
	return []int{slices.MaxFunc(window, func(a, b int) int { return cmp.Compare(end(a), end(b)) })}
}
