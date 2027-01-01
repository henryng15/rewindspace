//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// history2Group repeats the large replay of question 6, which once lost most
// changes with no flag, and replays each saved id a second time later.
func history2Group() {
	fmt.Println("\nEach run makes 12,502 changed paths with no stream, replays from FSEventsGetCurrentEventId at once, and replays the same id again 20 s later. `rewritten, removed, renamed, created` are the never replayed paths by kind.")
	table("run", "before the run", "replay", "never replayed", "rewritten", "removed", "renamed", "created", "events", "HistoryDone", "flagged events", "union of flags", "other paths reported")
	for run := 1; run <= 8; run++ {
		before := "nothing"
		if run > 4 {
			before = "100,000 files written"
			burstNoStream()
		}
		history2(run, before)
	}
}

func burstNoStream() {
	root := tempDir("noise")
	defer os.RemoveAll(root)
	for i := range 100000 {
		if i%500 == 0 {
			mkdir(root, fmt.Sprint(i/500))
		}
		write(filepath.Join(root, fmt.Sprint(i/500), fmt.Sprint(i)), "x")
	}
}

func history2(run int, before string) {
	root := tempDir("hist2")
	defer os.RemoveAll(root)
	d := mkdir(root, "d")
	name := func(i int) string { return filepath.Join(d, fmt.Sprintf("f%05d", i)) }
	const n = 10000
	for i := range n {
		write(name(i), "0")
	}
	time.Sleep(time.Second)
	id := currentEventID()
	type change struct{ path, kind string }
	var changes []change
	for i := range n {
		p := name(i)
		switch i % 4 {
		case 0:
			appendTo(p, "1")
			changes = append(changes, change{p, "rewritten"})
		case 1:
			check(os.Remove(p))
			changes = append(changes, change{p, "removed"})
		case 2:
			check(os.Rename(p, p+".r"))
			changes = append(changes, change{p, "renamed"}, change{p + ".r", "renamed"})
		case 3:
			write(p+".new", "n")
			changes = append(changes, change{p + ".new", "created"})
		}
	}
	replayOnce := func(label string) {
		s := Open(root, Options{Since: id, Latency: 0.05})
		defer s.Close()
		s.Quiet(5*time.Second, time.Minute)
		missing := map[string]int{}
		total := 0
		changed := map[string]bool{}
		for _, c := range changes {
			changed[c.path] = true
			if _, _, ok := s.Find(c.path, 0, 0); !ok {
				missing[c.kind]++
				total++
			}
		}
		var union uint32
		var flaggedEvents int
		var other []string
		done := false
		for _, e := range s.From(0) {
			union |= e.Flags
			if e.Flags&fHistoryDone != 0 {
				done = true
				continue
			}
			if e.Flags&(fMustScan|fUserDrop|fKernelDrop|fIDsWrapped) != 0 {
				flaggedEvents++
			}
			if !changed[e.Path] && len(other) < 5 {
				other = append(other, strings.TrimPrefix(e.Path, root)+" ("+flagString(e.Flags)+")")
			}
		}
		row(run, before, label, total, missing["rewritten"], missing["removed"], missing["renamed"], missing["created"], s.Len(), done, flaggedEvents, flagString(union), strings.Join(other, "<br>"))
	}
	replayOnce("at once")
	time.Sleep(20 * time.Second)
	replayOnce("20 s later")
}
