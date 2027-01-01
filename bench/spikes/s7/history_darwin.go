//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// historyGroup answers question 6.
func historyGroup() {
	root := tempDir("hist")
	defer os.RemoveAll(root)
	fmt.Printf("\nFSEventsCopyUUIDForDevice(%s): %q\n", "temp folder", deviceUUID(root))
	fmt.Println()
	table("changes while no stream ran", "id saved from", "wait before restart", "changed paths", "never replayed", "events", "HistoryDone", "start to HistoryDone (ms)", "MustScanSubDirs/Dropped events", "events before the saved id")
	for _, n := range []int{100, 10000} {
		for _, wait := range []time.Duration{0, 10 * time.Second} {
			for _, from := range []string{"stream latest id", "FSEventsGetCurrentEventId"} {
				replay(n, wait, from)
			}
		}
	}
	fmt.Printf("\n### Flags in a replay, for one path changed in several ways\n\n")
	d := tempDir("histf")
	defer os.RemoveAll(d)
	p := filepath.Join(d, "x")
	write(p, "0")
	time.Sleep(time.Second)
	id := currentEventID()
	appendTo(p, "1")
	time.Sleep(time.Second)
	check(os.Remove(p))
	time.Sleep(time.Second)
	write(p, "2")
	time.Sleep(time.Second)
	check(os.Rename(p, p+"2"))
	s := Open(d, Options{Since: id})
	s.Quiet(2*time.Second, 20*time.Second)
	fmt.Printf("append, delete, create, rename (1 s apart):\n\n")
	dump(d, s.From(0), time.Time{})
	s.Close()

	fmt.Printf("\n### Unusual sinceWhen values\n\n")
	table("sinceWhen", "events", "HistoryDone", "union of flags", "ms to HistoryDone")
	for _, c := range []struct {
		name string
		id   uint64
	}{{"1 (very old)", 1}, {"current id + 1,000,000,000 (ahead of the journal)", currentEventID() + 1_000_000_000}} {
		start := time.Now()
		s := Open(root, Options{Since: c.id})
		s.Quiet(5*time.Second, 40*time.Second)
		mark := s.Len()
		write(filepath.Join(root, "live"), "x")
		_, _, live := s.Wait(filepath.Join(root, "live"), mark, 0, 5*time.Second)
		var union uint32
		done, took := false, ""
		for _, e := range s.From(0) {
			union |= e.Flags
			if e.Flags&fHistoryDone != 0 {
				done, took = true, ms(e.At.Sub(start))
			}
		}
		row(c.name, s.Len(), done, flagString(union)+fmt.Sprintf("; live event afterwards: %v", live), took)
		s.Close()
		check(os.Remove(filepath.Join(root, "live")))
	}
}

func replay(n int, wait time.Duration, from string) {
	root := tempDir("hist")
	defer os.RemoveAll(root)
	d := mkdir(root, "d")
	name := func(i int) string { return filepath.Join(d, fmt.Sprintf("f%05d", i)) }
	for i := range n {
		write(name(i), "0")
	}
	mkdir(root, "sub", "deep")
	write(filepath.Join(root, "sub", "deep", "k"), "k")
	time.Sleep(time.Second)
	s := Open(root, Options{Latency: 0.01})
	s.Settle()
	seen := filepath.Join(root, "last-seen")
	// Before anything is delivered the latest id is still sinceWhen.
	empty := s.Latest()
	write(seen, "x")
	if _, _, ok := s.Wait(seen, 0, 0, 5*time.Second); !ok {
		panic("last-seen never delivered")
	}
	id := s.Latest()
	if n == 100 && wait == 0 {
		fmt.Printf("<!-- latest id of a stream with no delivery yet: %#x; after: %d, current %d -->\n", empty, id, currentEventID())
	}
	if from == "FSEventsGetCurrentEventId" {
		id = currentEventID()
	}
	s.Close()

	var changed []string
	for i := range n {
		p := name(i)
		switch i % 4 {
		case 0:
			appendTo(p, "1")
			changed = append(changed, p)
		case 1:
			check(os.Remove(p))
			changed = append(changed, p)
		case 2:
			check(os.Rename(p, p+".r"))
			changed = append(changed, p, p+".r")
		case 3:
			write(p+".new", "n")
			changed = append(changed, p+".new")
		}
	}
	check(os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "sub2")))
	changed = append(changed, filepath.Join(root, "sub"), filepath.Join(root, "sub2"))
	time.Sleep(wait)

	start := time.Now()
	s = Open(root, Options{Since: id, Latency: 0.05})
	defer s.Close()
	s.Quiet(3*time.Second, time.Minute)
	missing, dropped, before := 0, 0, 0
	done, took := false, "-"
	for _, p := range changed {
		if _, _, ok := s.Find(p, 0, 0); !ok {
			missing++
		}
	}
	for _, e := range s.From(0) {
		if e.Flags&fHistoryDone != 0 {
			done, took = true, ms(e.At.Sub(start))
			continue
		}
		if e.Flags&(fMustScan|fUserDrop|fKernelDrop) != 0 {
			dropped++
		}
		if e.ID <= id {
			before++
		}
	}
	row(n, from, wait, len(changed), missing, s.Len(), done, took, dropped, before)
}
