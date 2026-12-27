package store

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// ch is a change whose version id and seq are id.
func ch(id, atMS int64, path string) Change {
	return Change{VersionID: id, Seq: id, AtMS: atMS, Path: path}
}

func saved(id, atMS int64, path string) Change {
	c := ch(id, atMS, path)
	c.EditorSave = true
	return c
}

// scanned is a change with no event of its own, found by a scan or the
// ingest.
func scanned(id, atMS int64, path string) Change {
	c := ch(id, atMS, path)
	c.NoEvent = true
	return c
}

func restored(id, atMS, restoreID int64) Change {
	c := ch(id, atMS, "a")
	c.RestoreID = restoreID
	return c
}

// shape renders actions as "kind[ids] label", one per action.
func shape(actions []Action) string {
	names := map[ActionKind]string{ActionTerminalCommand: "term", ActionGitOp: "git",
		ActionEditorSession: "edit", ActionExternalBurst: "burst", ActionRestore: "restore"}
	var out []string
	for _, a := range actions {
		s := fmt.Sprintf("%s%v", names[a.Kind], a.VersionIDs)
		if a.Label != "" {
			s += " " + a.Label
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func TestGroup(t *testing.T) {
	cmd := func(start, end int64, line, cwd string) Command {
		return Command{StartMS: start, EndMS: end, Line: line, Cwd: cwd}
	}
	tests := []struct {
		name     string
		changes  []Change
		gitOps   []GitOp
		commands []Command
		want     string
	}{
		{name: "nothing", want: ""},

		{name: "burst joins gaps under 2 s",
			changes: []Change{ch(1, 1000, "a"), ch(2, 2999, "b"), ch(3, 4998, "c")},
			want:    "burst[1 2 3]"},
		{name: "burst closes after 2 s quiet",
			changes: []Change{ch(1, 1000, "a"), ch(2, 3000, "b")},
			want:    "burst[1]; burst[2]"},
		{name: "burst closes at 60 s total",
			changes: steadyChanges(33, 1875), // change 33 is 60000 ms after change 1
			want:    fmt.Sprintf("burst%v; burst[33]", ids(1, 32))},
		{name: "a change by another source to one of its files ends the burst",
			changes:  []Change{ch(1, 0, "a"), ch(2, 500, "a"), ch(3, 1500, "a")},
			commands: []Command{cmd(400, 600, "fmt", ".")},
			want:     "burst[1]; term[2] fmt; burst[3]"},
		{name: "a git operation on one of its files ends the burst",
			changes: []Change{ch(1, 0, "a"), ch(2, 500, "a"), ch(3, 1600, "b")},
			gitOps:  []GitOp{{FirstMS: 500, LastMS: 500}},
			want:    "burst[1]; git[2]; burst[3]"},
		{name: "a restore of one of its files ends the burst",
			changes: []Change{ch(1, 0, "a"), restored(2, 500, 7), ch(3, 1500, "b")},
			want:    "burst[1]; restore[2]; burst[3]"},
		{name: "an editor save of one of its files ends the burst",
			changes: []Change{ch(1, 0, "a"), saved(2, 500, "a"), ch(3, 1500, "b")},
			want:    "burst[1]; edit[2]; burst[3]"},
		{name: "a burst goes on across another source on other files",
			changes: []Change{ch(1, 0, "a"), saved(2, 500, "b"), ch(3, 1500, "c")},
			want:    "burst[1 3]; edit[2]"},
		{name: "changes at one time are in seq order",
			changes: []Change{{VersionID: 1, Seq: 2, Path: "a"}, {VersionID: 2, Seq: 1, Path: "b"}},
			want:    "burst[2 1]"},
		{name: "actions are ordered by seq, not by time",
			changes: []Change{ch(2, 0, "a"), ch(1, 5000, "b")},
			want:    "burst[1]; burst[2]"},

		{name: "editor saves of one file merge under 5 min",
			changes: []Change{saved(1, 1000, "a"), saved(2, 300999, "a"), saved(3, 600998, "a")},
			want:    "edit[1 2 3]"},
		{name: "editor saves 5 min apart split",
			changes: []Change{saved(1, 1000, "a"), saved(2, 301000, "a")},
			want:    "edit[1]; edit[2]"},
		{name: "editor sessions are per file",
			changes: []Change{saved(1, 1000, "a"), saved(2, 1100, "b"), saved(3, 1200, "a")},
			want:    "edit[1 3]; edit[2]"},
		{name: "a change by another source ends the file's editor session",
			changes: []Change{saved(1, 1000, "a"), ch(2, 2000, "a"), saved(3, 3000, "a")},
			want:    "edit[1]; burst[2]; edit[3]"},

		{name: "terminal window is start less 250 ms to end plus 500 ms",
			changes:  []Change{ch(1, 9749, "a"), ch(2, 9750, "b"), ch(3, 20500, "c"), ch(4, 20501, "d")},
			commands: []Command{cmd(10000, 20000, "make", ".")},
			want:     "burst[1]; term[2 3] make; burst[4]"},
		// Scenario S-01: the reported start is up to 133 ms late (spike S5).
		{name: "a command claims changes up to 250 ms before its reported start",
			changes:  rmChanges(),
			commands: []Command{cmd(1150, 1200, "rm -rf dist/ data/", ".")},
			want:     fmt.Sprintf("term%v rm -rf dist/ data/", ids(1, 305))},
		{name: "a change more than 250 ms before the start stays a burst",
			changes:  []Change{ch(1, 899, "a")},
			commands: []Command{cmd(1150, 1200, "rm -rf dist/ data/", ".")},
			want:     "burst[1]"},
		{name: "a command never claims an editor save in its lead",
			changes:  []Change{saved(1, 1100, "a")},
			commands: []Command{cmd(1150, 1200, "rm -rf dist/ data/", ".")},
			want:     "edit[1]"},
		{name: "a command never claims a scanned change in its lead",
			changes:  []Change{scanned(1, 1100, "a")},
			commands: []Command{cmd(1150, 1200, "rm -rf dist/ data/", ".")},
			want:     "burst[1]"},
		{name: "a change in the lead of one command while another runs combines them",
			changes:  []Change{ch(1, 1500, "a"), ch(2, 1900, "a"), ch(3, 2500, "a")},
			commands: []Command{cmd(1000, 3000, "one", "."), cmd(2000, 4000, "two", ".")},
			want:     "term[1] one; term[2 3] 2 terminal commands"},
		// Review of S-01, finding 1: B runs after A in one terminal (type
		// ahead, an agent), so A's last changes are A's alone.
		{name: "a change in the lead of a command that starts after another ended stays with that one",
			changes:  dataDeletes(300, 1000),
			commands: []Command{cmd(990, 1300, "rm -rf data/", "."), cmd(1400, 1420, "ls", ".")},
			want:     fmt.Sprintf("term%v rm -rf data/", ids(1, 300))},
		{name: "a change in the lead of a command that starts before another ends combines them",
			changes:  []Change{ch(1, 1100, "a"), ch(2, 1300, "a")},
			commands: []Command{cmd(1000, 1300, "one", "."), cmd(1250, 1500, "two", ".")},
			want:     "term[1 2] 2 terminal commands"},
		{name: "the lead of a running command wins over the tail of an ended one",
			changes:  []Change{ch(1, 2050, "a")},
			commands: []Command{cmd(1000, 2000, "one", "."), cmd(2100, 3000, "two", ".")},
			want:     "term[1] two"},
		{name: "running command has no end",
			changes:  []Change{ch(1, 1000, "a"), ch(2, 900000, "b")},
			commands: []Command{cmd(1000, 0, "npm run dev", ".")},
			want:     "term[1 2] npm run dev"},
		{name: "commands running at the same time are combined",
			changes: []Change{ch(1, 1500, "a/x"), ch(2, 2500, "a/x"), ch(3, 2600, "b/y"), ch(4, 3500, "b/y")},
			commands: []Command{
				cmd(1000, 3000, "one", "."),
				cmd(2000, 4000, "two", "b"),
			},
			want: "term[1 2] one; term[3] 2 terminal commands; term[4] two"},
		{name: "each set of running commands is its own action",
			changes: []Change{ch(1, 2500, "x"), ch(2, 3500, "x")},
			commands: []Command{
				cmd(1000, 9000, "one", "."),
				cmd(2000, 8000, "two", "."),
				cmd(3000, 7000, "three", "."),
			},
			want: "term[1] 2 terminal commands; term[2] 3 terminal commands"},
		{name: "a running command wins over the tail of an ended one",
			changes:  []Change{ch(1, 2200, "c")},
			commands: []Command{cmd(1000, 2000, "one", "."), cmd(2100, 3000, "two", ".")},
			want:     "term[1] two"},
		{name: "cwd prefers the tail of an ended command",
			changes:  []Change{ch(1, 2200, "a/x"), ch(2, 2300, "b/y"), ch(3, 2400, "ab")},
			commands: []Command{cmd(1000, 2000, "one", "a"), cmd(2100, 3000, "two", "b")},
			want:     "term[1] one; term[2] two; burst[3]"},
		{name: "cwd chooses between two tails",
			changes:  []Change{ch(1, 2400, "a/x"), ch(2, 2410, "z")},
			commands: []Command{cmd(1000, 2000, "one", "a"), cmd(2100, 2300, "two", "")},
			want:     "term[1] one; burst[2]"},

		{name: "git window runs to 1 s after the last change",
			changes: []Change{ch(1, 9999, "a"), ch(2, 10000, ".git/index"), ch(3, 13000, "b"), ch(4, 13001, "c")},
			gitOps:  []GitOp{{FirstMS: 10000, LastMS: 12000, Label: "reset: moving to HEAD"}},
			want:    "burst[1]; git[2 3] reset: moving to HEAD; burst[4]"},
		{name: "git windows that overlap are one operation with the newest label",
			changes: []Change{ch(1, 1000, "a"), ch(2, 3500, "b")},
			gitOps:  []GitOp{{FirstMS: 2000, LastMS: 3000, Label: "new"}, {FirstMS: 1000, LastMS: 1000, Label: "old"}},
			want:    "git[1 2] new"},
		{name: "git windows that do not overlap are separate operations",
			changes: []Change{ch(1, 1000, "a"), ch(2, 2001, "b")},
			gitOps:  []GitOp{{FirstMS: 1000, LastMS: 1000, Label: "one"}, {FirstMS: 2001, LastMS: 2001, Label: "two"}},
			want:    "git[1] one; git[2] two"},
		{name: "an operation inside an unlabelled one gives the label",
			changes: []Change{ch(1, 1000, "a")},
			gitOps:  []GitOp{{FirstMS: 1000, LastMS: 5000}, {FirstMS: 2000, LastMS: 3000, Label: "checkout"}},
			want:    "git[1] checkout"},
		{name: "git wins over terminal and editor",
			changes:  []Change{ch(1, 1100, "a"), saved(2, 1200, "b")},
			gitOps:   []GitOp{{FirstMS: 1000, LastMS: 1500}},
			commands: []Command{cmd(900, 3000, "git reset --hard", ".")},
			want:     "git[1 2]"},
		{name: "a command never claims an editor save",
			changes:  []Change{saved(1, 1100, "a"), ch(2, 1200, "a"), saved(3, 1300, "a")},
			commands: []Command{cmd(1000, 2000, "fmt", ".")},
			want:     "edit[1]; term[2] fmt; edit[3]"},
		{name: "a command claims only the paths in its cwd",
			changes:  []Change{ch(1, 1500, "src/a"), ch(2, 1600, "docs/b"), ch(3, 1700, "src")},
			commands: []Command{cmd(1000, 3000, "make", "src")},
			want:     "term[1] make; burst[2 3]"},
		{name: "a command whose cwd is outside or unknown claims nothing",
			changes:  []Change{ch(1, 1500, "a")},
			commands: []Command{cmd(1000, 3000, "ssh host", "")},
			want:     "burst[1]"},
		{name: "a command never claims a change with no event of its own",
			changes:  []Change{scanned(1, 1500, "a"), ch(2, 1600, "b")},
			commands: []Command{cmd(1000, 0, "npm run dev", ".")},
			want:     "burst[1]; term[2] npm run dev"},
		{name: "restore wins over everything and groups by restore",
			changes:  []Change{restored(1, 1100, 7), restored(2, 90000, 7), restored(3, 90001, 8)},
			gitOps:   []GitOp{{FirstMS: 1000, LastMS: 1500}},
			commands: []Command{cmd(1000, 2000, "make", ".")},
			want:     "restore[1 2]; restore[3]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shape(Group(tt.changes, tt.gitOps, tt.commands)); got != tt.want {
				t.Errorf("Group:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// The range of an action covers its versions whatever order they come in,
// and the input is not reordered.
func TestGroupRange(t *testing.T) {
	changes := []Change{
		{VersionID: 30, Seq: 6, AtMS: 1200, Path: "b"},
		{VersionID: 10, Seq: 5, AtMS: 1500, Path: "a"},
	}
	in := slices.Clone(changes)
	got := Group(changes, nil, nil)
	if len(got) != 1 {
		t.Fatalf("got %d actions, want 1", len(got))
	}
	a := got[0]
	if a.StartedSeq != 5 || a.EndedSeq != 6 || a.StartedAtMS != 1200 || a.EndedAtMS != 1500 {
		t.Errorf("range: seq %d-%d, ms %d-%d, want 5-6 and 1200-1500", a.StartedSeq, a.EndedSeq, a.StartedAtMS, a.EndedAtMS)
	}
	if !slices.Equal(changes, in) {
		t.Errorf("Group changed its input: %v", changes)
	}
}

// rmChanges are the deletes of "rm -rf dist/ data/": 5 dist/ files at
// 1000-1004, then 300 data/ files at 1005-1035.
func rmChanges() []Change {
	var out []Change
	for i := range int64(5) {
		out = append(out, ch(i+1, 1000+i, fmt.Sprintf("dist/b%d.js", i)))
	}
	for i := range int64(300) {
		out = append(out, ch(i+6, 1005+i*30/299, fmt.Sprintf("data/f%03d.csv", i)))
	}
	return out
}

// dataDeletes are n deletes of data/ files, one per ms from fromMS.
func dataDeletes(n, fromMS int64) []Change {
	var out []Change
	for i := range n {
		out = append(out, ch(i+1, fromMS+i, fmt.Sprintf("data/f%03d.csv", i)))
	}
	return out
}

func steadyChanges(n, stepMS int64) []Change {
	var out []Change
	for i := range n {
		out = append(out, ch(i+1, i*stepMS, "a"))
	}
	return out
}

func ids(from, to int64) []int64 {
	var out []int64
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// TestGroupClosesAt: ClosesAtMS is the end of each window, so a change just
// before it joins the action and a change at it does not (T1.3.7: the
// timeline writer writes an action once its window has closed).
func TestGroupClosesAt(t *testing.T) {
	cmd := func(start, end int64) Command { return Command{StartMS: start, EndMS: end, Line: "make", Cwd: "."} }
	tests := []struct {
		name     string
		changes  []Change
		gitOps   []GitOp
		commands []Command
		closes   int64
		next     func(atMS int64) Change // a later change of the same source
	}{
		{name: "burst after 2 s quiet", changes: []Change{ch(1, 1000, "a"), ch(2, 2500, "b")}, closes: 4500,
			next: func(at int64) Change { return ch(9, at, "z") }},
		{name: "burst after 60 s", changes: steadyChanges(40, 1500), closes: 60000,
			next: func(at int64) Change { return ch(99, at, "z") }},
		{name: "git_op 1 s after the last .git change", changes: []Change{ch(1, 1200, "a")},
			gitOps: []GitOp{{FirstMS: 1000, LastMS: 1500, Label: "checkout"}}, closes: 2501,
			next: func(at int64) Change { return ch(9, at, "z") }},
		{name: "terminal_command 500 ms after its end", changes: []Change{ch(1, 1200, "a")},
			commands: []Command{cmd(1000, 2000)}, closes: 2501,
			next: func(at int64) Change { return ch(9, at, "z") }},
		{name: "combined commands when one ends", changes: []Change{ch(1, 1500, "a")},
			commands: []Command{cmd(1000, 2000), cmd(1100, 3000)}, closes: 2001,
			next: func(at int64) Change { return ch(9, at, "z") }},
		{name: "editor_session 5 min after the last save", changes: []Change{saved(1, 1000, "a")}, closes: 301000,
			next: func(at int64) Change { return saved(9, at, "a") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Group(tt.changes, tt.gitOps, tt.commands)
			if len(got) != 1 || got[0].ClosesAtMS != tt.closes {
				t.Fatalf("Group = %+v, want one action closing at %d", got, tt.closes)
			}
			in := Group(append(slices.Clone(tt.changes), tt.next(tt.closes-1)), tt.gitOps, tt.commands)
			if len(in) != 1 {
				t.Errorf("a change at %d does not join: %s", tt.closes-1, shape(in))
			}
			out := Group(append(slices.Clone(tt.changes), tt.next(tt.closes)), tt.gitOps, tt.commands)
			if len(out) != 2 {
				t.Errorf("a change at %d joins: %s", tt.closes, shape(out))
			}
		})
	}
	for _, cmds := range [][]Command{{cmd(1000, 0)}, {cmd(1000, 0), cmd(1100, 0)}} {
		running := Group([]Change{ch(1, 1200, "a")}, nil, cmds)
		if len(running) != 1 || running[0].ClosesAtMS != math.MaxInt64 {
			t.Errorf("running commands %v: %+v, want ClosesAtMS max", cmds, running)
		}
	}
}

// An editor session or a burst that another source ended closes with the
// action of the change that ended it, so it is written together with it:
// the writer then never needs that action's versions to keep it ended.
func TestGroupClosesWhenEnded(t *testing.T) {
	session := Group([]Change{saved(1, 1000, "p"), ch(2, 10200, "p")}, nil,
		[]Command{{StartMS: 10000, EndMS: 10500, Line: "npm run format", Cwd: "."}})
	if len(session) != 2 || session[0].Kind != ActionEditorSession || session[0].ClosesAtMS != 11001 || session[1].ClosesAtMS != 11001 {
		t.Errorf("session ended by a command: %+v, want both closing at 11001", session)
	}
	burst := Group([]Change{ch(1, 0, "f"), ch(2, 800, "f"), ch(3, 900, "g")}, nil,
		[]Command{{StartMS: 500, EndMS: 1000, Line: "make", Cwd: "."}})
	if len(burst) != 2 || burst[0].Kind != ActionExternalBurst || burst[0].ClosesAtMS != 1501 {
		t.Errorf("burst ended by a command: %+v, want it closing at 1501", burst)
	}
	gitEnded := Group([]Change{ch(1, 0, "f"), ch(2, 300, "f")}, []GitOp{{FirstMS: 300, LastMS: 300}}, nil)
	if len(gitEnded) != 2 || gitEnded[0].ClosesAtMS != 1301 {
		t.Errorf("burst ended by a git operation: %+v, want it closing at 1301", gitEnded)
	}
	open := Group([]Change{saved(1, 1000, "p"), ch(2, 2000, "q")}, nil, nil)
	if len(open) != 2 || open[0].ClosesAtMS != 301000 {
		t.Errorf("session not ended: %+v, want it closing at 301000", open)
	}
	// A session ended by a burst that another burst-ending change ends in
	// turn closes with the last of the chain: an ended ender passes its
	// close on.
	chain := Group([]Change{saved(1, 1000, "p"), ch(2, 5000, "p"), ch(3, 5500, "p")}, nil,
		[]Command{{StartMS: 5400, EndMS: 5600, Line: "fmt", Cwd: "."}})
	if len(chain) != 3 || chain[0].ClosesAtMS != chain[1].ClosesAtMS || chain[1].ClosesAtMS != 6101 {
		t.Errorf("chain: %+v, want the session and the burst closing with the command at 6101", chain)
	}
}
