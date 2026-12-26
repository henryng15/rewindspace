package store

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

// The windows of docs/02-architecture.md section 5.6, in milliseconds.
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
// docs/02-architecture.md section 5.6 and returns the actions by StartedSeq.
// It reads its arguments only.
func Group(changes []Change, gitOps []GitOp, commands []Command) []Action {
	return nil
}
