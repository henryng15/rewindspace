//go:build darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var traceDir string

type traceOp struct {
	T     float64 `json:"t_ms"`
	Op    string  `json:"op"`
	Path  string  `json:"path"`
	To    string  `json:"to,omitempty"`
	Inode uint64  `json:"inode,omitempty"`
}

type traceEvent struct {
	T     float64  `json:"t_ms"`
	Batch int      `json:"batch"`
	Path  string   `json:"path"`
	Flags []string `json:"flags"`
	Raw   uint32   `json:"flags_raw"`
	ID    uint64   `json:"id"`
	Inode uint64   `json:"inode"`
}

// trace is one recorded scenario. Paths are relative to the watched root, "."
// is the root; times are from the start of the operations.
type trace struct {
	Scenario string       `json:"scenario"`
	Machine  string       `json:"machine"`
	Latency  float64      `json:"stream_latency_s"`
	Flags    uint32       `json:"create_flags"`
	Omitted  int          `json:"events_omitted,omitempty"`
	Ops      []traceOp    `json:"ops"`
	Events   []traceEvent `json:"events"`
}

type recorder struct {
	root  string
	start time.Time
	ops   []traceOp
}

func (r *recorder) rel(p string) string {
	if p == r.root {
		return "."
	}
	rel, ok := strings.CutPrefix(p, r.root+"/")
	if !ok {
		// The outside folder is a sibling of the root.
		return "(outside)/" + strings.TrimPrefix(p, filepath.Dir(r.root)+"/outside/")
	}
	return rel
}

func (r *recorder) log(op, path, to string) {
	o := traceOp{T: float64(time.Since(r.start).Microseconds()) / 1000, Op: op, Path: r.rel(path)}
	p := path
	if to != "" {
		o.To, p = r.rel(to), to
	}
	o.Inode = inodeOf(p)
	r.ops = append(r.ops, o)
}

func (r *recorder) p(name string) string { return filepath.Join(r.root, name) }
func (r *recorder) create(name, c string) {
	write(r.p(name), c)
	r.log("create-write-close", r.p(name), "")
}
func (r *recorder) overwrite(name, c string) {
	write(r.p(name), c)
	r.log("truncate-write-close", r.p(name), "")
}
func (r *recorder) append(name, c string) {
	appendTo(r.p(name), c)
	r.log("append-close", r.p(name), "")
}
func (r *recorder) rename(a, b string) {
	check(os.Rename(a, b))
	r.log("rename", a, b)
}
func (r *recorder) remove(name string) {
	check(os.Remove(r.p(name)))
	r.log("remove", r.p(name), "")
}

// record makes a root, lets setup fill it, starts a stream, runs f and writes
// what was delivered to <name>.json.
func record(name string, setup func(root, outside string), f func(r *recorder, s *Stream)) {
	base := tempDir("tr")
	defer os.RemoveAll(base)
	root, out := mkdir(base, "root"), mkdir(base, "outside")
	if setup != nil {
		setup(root, out)
	}
	time.Sleep(time.Second)
	s := Open(root, Options{Latency: 0.05})
	defer s.Close()
	mark := s.Settle()
	r := &recorder{root: root, start: time.Now()}
	f(r, s)
	s.Flush()
	s.Quiet(time.Second, 20*time.Second)
	s.SetStall(0, 0)
	s.Flush()
	s.Quiet(time.Second, 20*time.Second)
	evs := s.From(mark)
	t := trace{Scenario: name, Machine: "macOS " + osVersion() + " " + runtime.GOARCH + ", APFS", Latency: 0.05, Flags: defaultFlags, Ops: r.ops, Events: []traceEvent{}}
	for i, e := range evs {
		// A large trace keeps its start, its end and every flagged event.
		if len(evs) > 150 && i >= 60 && i < len(evs)-20 && e.Flags&(fMustScan|fUserDrop|fKernelDrop) == 0 {
			t.Omitted++
			continue
		}
		var flags []string
		if e.Flags != 0 {
			flags = strings.Split(flagString(e.Flags), ",")
		}
		t.Events = append(t.Events, traceEvent{float64(e.At.Sub(r.start).Microseconds()) / 1000, e.Batch, r.rel(e.Path), flags, e.Flags, e.ID, e.Inode})
	}
	// One line per operation and per event keeps the files small and readable.
	var b strings.Builder
	head := t
	head.Ops, head.Events = nil, nil
	hb, err := json.Marshal(head)
	check(err)
	b.WriteString(strings.TrimSuffix(string(hb), `,"ops":null,"events":null}`))
	lines := func(key string, n int, item func(int) any) {
		fmt.Fprintf(&b, ",\n%q:[", key)
		for i := range n {
			line, err := json.Marshal(item(i))
			check(err)
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
			b.Write(line)
		}
		b.WriteString("]")
	}
	lines("ops", len(t.Ops), func(i int) any { return t.Ops[i] })
	lines("events", len(t.Events), func(i int) any { return t.Events[i] })
	b.WriteString("}\n")
	if !json.Valid([]byte(b.String())) {
		panic("invalid trace " + name)
	}
	check(os.WriteFile(filepath.Join(traceDir, name+".json"), []byte(b.String()), 0o644))
	row(name, len(t.Ops), len(t.Events), t.Omitted, b.Len())
}

var osVersion = sync.OnceValue(func() string {
	return strings.TrimSpace(output("sw_vers", "-productVersion"))
})

// tracesGroup records the event traces that are replayed on Linux.
func tracesGroup() {
	check(os.MkdirAll(traceDir, 0o755))
	table("trace", "ops", "events", "events omitted", "bytes")
	pause := func() { time.Sleep(300 * time.Millisecond) }
	file := func(name string) func(string, string) {
		return func(root, _ string) { write(filepath.Join(root, name), "old") }
	}
	record("in-place-write", file("a.txt"), func(r *recorder, _ *Stream) { r.overwrite("a.txt", "new") })
	record("atomic-save", file("a.txt"), func(r *recorder, _ *Stream) {
		r.create(".a.txt.tmp", "new")
		r.rename(r.p(".a.txt.tmp"), r.p("a.txt"))
	})
	record("create-delete", nil, func(r *recorder, _ *Stream) {
		r.create("a.txt", "one")
		r.remove("a.txt")
	})
	record("create-delete-recreate", nil, func(r *recorder, _ *Stream) {
		r.create("a.txt", "one")
		r.remove("a.txt")
		r.create("a.txt", "two")
	})
	record("append-after-20s", nil, func(r *recorder, _ *Stream) {
		r.create("a.txt", "one")
		time.Sleep(20 * time.Second)
		r.append("a.txt", "two")
	})
	record("rename-pair", file("a.txt"), func(r *recorder, _ *Stream) { r.rename(r.p("a.txt"), r.p("b.txt")) })
	record("rename-over-existing", func(root, _ string) {
		write(filepath.Join(root, "a.txt"), "a")
		write(filepath.Join(root, "b.txt"), "b")
	}, func(r *recorder, _ *Stream) { r.rename(r.p("a.txt"), r.p("b.txt")) })
	tree := func(dir string) {
		mkdir(dir, "sub")
		write(filepath.Join(dir, "x"), "x")
		write(filepath.Join(dir, "sub", "y"), "y")
	}
	record("folder-rename", func(root, _ string) { tree(filepath.Join(root, "tree")) }, func(r *recorder, _ *Stream) {
		r.rename(r.p("tree"), r.p("tree2"))
		pause()
		r.append("tree2/sub/y", "z")
	})
	var out string
	record("folder-moved-in-and-out", func(root, outside string) {
		out = outside
		tree(filepath.Join(outside, "in"))
		tree(filepath.Join(root, "leaving"))
	}, func(r *recorder, _ *Stream) {
		r.rename(filepath.Join(out, "in"), r.p("in"))
		pause()
		r.rename(r.p("leaving"), filepath.Join(out, "leaving"))
		pause()
		appendTo(filepath.Join(out, "leaving", "x"), "z")
		r.log("append-close", filepath.Join(out, "leaving", "x"), "")
	})
	record("case-only-rename", file("case.txt"), func(r *recorder, _ *Stream) { r.rename(r.p("case.txt"), r.p("CASE.txt")) })
	record("drop-flagged-on-root", func(root, _ string) {
		for i := range 200 {
			mkdir(root, fmt.Sprintf("d%03d", i))
		}
	}, func(r *recorder, s *Stream) {
		s.SetStall(0, 5*time.Second)
		for i := range 10000 {
			write(r.p(fmt.Sprintf("d%03d/f%05d", i%200, i)), "x")
		}
		r.ops = append(r.ops, traceOp{T: float64(time.Since(r.start).Microseconds()) / 1000, Op: "create-write-close 10000 files, callback blocked 5 s", Path: "d{i%200:03d}/f{i:05d}"})
	})
	img := filepath.Join(tempDir("trimg"), "img.dmg")
	defer os.RemoveAll(filepath.Dir(img))
	run("hdiutil", "create", "-size", "20m", "-fs", "APFS", "-volname", "s7trace", img)
	record("mount-unmount", func(root, _ string) { mkdir(root, "mnt") }, func(r *recorder, _ *Stream) {
		run("hdiutil", "attach", "-nobrowse", "-mountpoint", r.p("mnt"), img)
		r.log("hdiutil-attach", r.p("mnt"), "")
		pause()
		r.create("mnt/a.txt", "a")
		pause()
		run("hdiutil", "detach", "-force", r.p("mnt"))
		r.log("hdiutil-detach", r.p("mnt"), "")
	})
}
