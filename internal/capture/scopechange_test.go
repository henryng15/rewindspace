//go:build linux

package capture

import (
	"os"
	"path/filepath"
	"testing"
)

// A scope change, and the scope before and after it, for the regression
// tests of issue #103: path is a file the change takes out.
type scopeChange struct {
	name         string
	path         string
	before, next func(t *testing.T, root string) *Scope
}

func scopeChanges() []scopeChange {
	secrets := func(on bool) func(t *testing.T, root string) *Scope {
		return func(t *testing.T, root string) *Scope {
			t.Helper()
			s, err := NewScope(os.DirFS(root), nil, on, true)
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
	}
	return []scopeChange{
		{"exclude", "out/a.txt",
			func(t *testing.T, root string) *Scope { return scopeFor(t, root) },
			func(t *testing.T, root string) *Scope { return scopeFor(t, root, "out/") }},
		// Spec 1.4: protect_secrets turned off excludes the secret file.
		{"protectSecrets false", ".env", secrets(true), secrets(false)},
	}
}

// scopeSched is a scheduler with the scope before c, the file of c on
// disk and its read in flight.
func scopeSched(t *testing.T, c scopeChange) *sched {
	t.Helper()
	h := newSched(t)
	h.s.SetScope(c.before(t, h.root))
	put(t, h.root, c.path, "before")
	h.readOnce(c.path)
	return h
}

// wantGone checks that p, never durable, is out of the table.
func (h *sched) wantGone(p string) {
	h.t.Helper()
	if e, ok := h.tab.Lookup(p); ok {
		h.t.Errorf("entry of %s, never durable, after the scope took it out: %+v, want none", p, e)
	}
}

// wantClean checks that p is clean at version v.
func (h *sched) wantClean(p string, v int64) {
	h.t.Helper()
	if e, ok := h.tab.Lookup(p); !ok || e.State != PathClean || e.Version != v {
		h.t.Errorf("entry of %s after the scope took it out = %+v, %v; want clean at version %d", p, e, ok, v)
	}
}

// Issue #103: a read in flight when the scope takes its path out ends
// with a stat that changed. Its retry is not offered: the path is
// forgotten (or clean at its durable version), as SetScope leaves a
// pending read.
func TestSchedScopeChangeReadChanged(t *testing.T) {
	for _, c := range scopeChanges() {
		t.Run(c.name, func(t *testing.T) {
			h := scopeSched(t, c)
			h.s.SetScope(c.next(t, h.root))
			h.s.Complete(read(c.path), Result{Outcome: OutcomeChanged})
			h.after(settleDelay)
			h.after(quietDelay)
			h.want()
			h.wantGone(c.path)
		})
		t.Run(c.name+" durable before", func(t *testing.T) {
			h := newSched(t)
			h.s.SetScope(c.before(t, h.root))
			put(t, h.root, c.path, "before")
			h.durable(c.path, 3)
			h.readOnce(c.path)
			h.s.SetScope(c.next(t, h.root))
			h.s.Complete(read(c.path), Result{Outcome: OutcomeChanged})
			h.after(settleDelay)
			h.want()
			h.wantClean(c.path, 3)
		})
	}
}

// Issue #103: a read in flight that a change dirtied before the scope
// took its path out, by an event or by a scan, ends durable. It is not
// read again: the path is clean at the version the read made.
func TestSchedScopeChangeReadDirtied(t *testing.T) {
	for _, c := range scopeChanges() {
		t.Run(c.name+" event", func(t *testing.T) {
			h := scopeSched(t, c)
			h.ev(OpModify, c.path)
			h.s.SetScope(c.next(t, h.root))
			h.s.Complete(read(c.path), durableResult(diskStat(t, h.root, c.path), 1))
			h.after(settleDelay)
			h.want()
			h.wantClean(c.path, 1)
		})
		t.Run(c.name+" scan", func(t *testing.T) {
			h := scopeSched(t, c)
			h.s.SetScope(c.next(t, h.root))
			st := diskStat(t, h.root, c.path)
			st.CtimeNs++
			// A scan with the old scope finds the path being read.
			h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeModified, Path: c.path, Stat: st}}}, nil)
			h.s.Complete(read(c.path), durableResult(diskStat(t, h.root, c.path), 1))
			h.after(settleDelay)
			h.want()
			h.wantClean(c.path, 1)
		})
	}
}

// Issue #103: a scan that started with the old scope (a worker scan, the
// start reconcile scan or a pass of the unwatched loop) reports its
// result after the scope took a path out. The candidate is not read.
func TestSchedScopeChangeScanned(t *testing.T) {
	for _, c := range scopeChanges() {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			old := c.before(t, h.root)
			h.s.SetScope(old)
			put(t, h.root, c.path, "before")
			res, err := Scan(h.root, old, ".", h.tab)
			if err != nil {
				t.Fatal(err)
			}
			h.s.SetScope(c.next(t, h.root))
			h.s.Scanned(scanOf("."), res, nil)
			h.after(settleDelay)
			h.want()
			h.wantGone(c.path)
		})
	}
}

// Review of PR #104, should-fix 1: a scan that started with the old scope
// reports the delete of a path the new scope took out. The scheduler
// judges it by its own scope, as it judges a delete event: no tombstone,
// and the path stays clean at its durable version. A read in progress of
// the path ends as its outcome says; here the daemon's reader found the
// path out of scope and did not read it.
func TestSchedScopeChangeScannedDeleted(t *testing.T) {
	for _, c := range scopeChanges() {
		for _, inFlight := range []bool{false, true} {
			name := c.name
			if inFlight {
				name += " in flight"
			}
			t.Run(name, func(t *testing.T) {
				h := newSched(t)
				old := c.before(t, h.root)
				h.s.SetScope(old)
				put(t, h.root, c.path, "before")
				h.durable(c.path, 3)
				if inFlight {
					h.ev(OpModify, c.path)
					h.after(settleDelay)
					h.want(read(c.path))
				}
				h.s.SetScope(c.next(t, h.root))
				if err := os.Remove(filepath.Join(h.root, c.path)); err != nil {
					t.Fatal(err)
				}
				res, err := Scan(h.root, old, ".", h.tab)
				if err != nil {
					t.Fatal(err)
				}
				h.s.Scanned(scanOf("."), res, nil)
				if inFlight {
					h.s.Complete(read(c.path), Result{Outcome: OutcomeChanged})
				}
				h.after(settleDelay)
				h.after(quietDelay)
				h.want()
				h.wantClean(c.path, 3)
			})
		}
	}
}

// Review of PR #104, nit 1: an ingest path the walk found under the old
// scope, and the target of a rename not stored, are not read after the
// scope took them out: enqueue judges them by the scheduler's scope
// (issue #103).
func TestSchedScopeChangeIngest(t *testing.T) {
	for _, c := range scopeChanges() {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			h.s.SetScope(c.before(t, h.root))
			put(t, h.root, c.path, "before")
			st := diskStat(t, h.root, c.path)
			h.s.SetScope(c.next(t, h.root))
			h.s.Ingest(c.path, IngestUntracked, st)
			h.after(settleDelay)
			h.want()
			h.wantGone(c.path)
		})
	}
}

func TestSchedScopeChangeRenameLost(t *testing.T) {
	for _, c := range scopeChanges() {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			h.s.SetScope(c.before(t, h.root))
			put(t, h.root, "src.txt", "before")
			h.durable("src.txt", 7)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(h.root, c.path)), 0o700); err != nil {
				t.Fatal(err)
			}
			h.mv("src.txt", c.path, 5)
			h.want(renamed("src.txt", c.path, 7))
			h.s.SetScope(c.next(t, h.root))
			h.s.Complete(renamed("src.txt", c.path, 7), Result{Outcome: OutcomeChanged})
			h.want(tomb("src.txt", 7))
			h.after(settleDelay)
			h.after(quietDelay)
			h.want()
			h.wantGone(c.path)
		})
	}
}
