//go:build darwin

// Command s7 is the spike S7 probe of macOS file watching: it measures what
// FSEvents and kqueue report on APFS and prints the results as Markdown. Each
// -group answers one question of docs/spikes/S7.md.
package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// Create flags of FSEventStreamCreate.
const (
	useCFTypes      = 0x01
	noDefer         = 0x02
	watchRoot       = 0x04
	fileEvents      = 0x10
	useExtendedData = 0x40

	defaultFlags = useCFTypes | noDefer | watchRoot | fileEvents | useExtendedData
	sinceNow     = ^uint64(0)
)

// Event flags.
const (
	fMustScan    = 0x1
	fUserDrop    = 0x2
	fKernelDrop  = 0x4
	fIDsWrapped  = 0x8
	fHistoryDone = 0x10
	fRootChanged = 0x20
	fCreated     = 0x100
	fRemoved     = 0x200
	fInodeMeta   = 0x400
	fRenamed     = 0x800
	fModified    = 0x1000
	fIsDir       = 0x20000
)

var flagNames = []struct {
	bit  uint32
	name string
}{
	{fMustScan, "MustScanSubDirs"},
	{fUserDrop, "UserDropped"},
	{fKernelDrop, "KernelDropped"},
	{fIDsWrapped, "IdsWrapped"},
	{fHistoryDone, "HistoryDone"},
	{fRootChanged, "RootChanged"},
	{0x40, "Mount"},
	{0x80, "Unmount"},
	{fCreated, "Created"},
	{fRemoved, "Removed"},
	{fInodeMeta, "InodeMetaMod"},
	{fRenamed, "Renamed"},
	{fModified, "Modified"},
	{0x2000, "FinderInfoMod"},
	{0x4000, "ChangeOwner"},
	{0x8000, "XattrMod"},
	{0x10000, "IsFile"},
	{fIsDir, "IsDir"},
	{0x40000, "IsSymlink"},
	{0x80000, "OwnEvent"},
	{0x100000, "IsHardlink"},
	{0x200000, "IsLastHardlink"},
	{0x400000, "Cloned"},
}

func flagString(f uint32) string {
	var parts []string
	for _, n := range flagNames {
		if f&n.bit != 0 {
			parts = append(parts, n.name)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

// Options are the parameters of one stream; zero values mean the defaults.
type Options struct {
	Latency float64
	Since   uint64
	Flags   uint32
	Also    []string // further paths of the same stream
	Second  string   // path of a second stream on the same queue
}

// Ev is one delivered event.
type Ev struct {
	Path  string
	Flags uint32
	ID    uint64
	Inode uint64
	At    time.Time
	Batch int
}

// Stream collects the events of one FSEvents stream.
type Stream struct {
	c  unsafe.Pointer
	c2 unsafe.Pointer
	h  uintptr

	mu     sync.Mutex
	evs    []Ev
	byPath map[string][]int
	batch  int
	signal chan struct{}
	stall  time.Duration // slept after every delivery
	stall1 time.Duration // slept once, after the next delivery
}

func newStream(h uintptr) *Stream {
	return &Stream{h: h, byPath: map[string][]int{}, signal: make(chan struct{})}
}

func (s *Stream) add(path string, flags uint32, id, inode uint64) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	path = strings.TrimSuffix(path, "/")
	s.byPath[path] = append(s.byPath[path], len(s.evs))
	s.evs = append(s.evs, Ev{path, flags, id, inode, now, s.batch})
}

func (s *Stream) endBatch() {
	s.mu.Lock()
	s.batch++
	close(s.signal)
	s.signal = make(chan struct{})
	d := s.stall + s.stall1
	s.stall1 = 0
	s.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
}

// SetStall makes every delivery sleep for each, and the next one also for once.
func (s *Stream) SetStall(each, once time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stall, s.stall1 = each, once
}

// Len is the number of events delivered so far.
func (s *Stream) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.evs)
}

// From returns the events from index i on.
func (s *Stream) From(i int) []Ev {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.evs[i:])
}

// Find returns the first event of path at index from or later whose flags
// meet mask (0 matches every event), with its index.
func (s *Stream) Find(path string, from int, mask uint32) (Ev, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.byPath[path]
	for _, i := range idx[sort.SearchInts(idx, from):] {
		if mask == 0 || s.evs[i].Flags&mask != 0 {
			return s.evs[i], i, true
		}
	}
	return Ev{}, 0, false
}

// Wait waits for such an event.
func (s *Stream) Wait(path string, from int, mask uint32, timeout time.Duration) (Ev, int, bool) {
	deadline := time.After(timeout)
	for {
		s.mu.Lock()
		sig := s.signal
		s.mu.Unlock()
		if e, i, ok := s.Find(path, from, mask); ok {
			return e, i, true
		}
		select {
		case <-sig:
		case <-deadline:
			return Ev{}, 0, false
		}
	}
}

// Quiet waits until nothing was delivered for idle, at most max.
func (s *Stream) Quiet(idle, max time.Duration) {
	end := time.Now().Add(max)
	for time.Now().Before(end) {
		s.mu.Lock()
		sig := s.signal
		s.mu.Unlock()
		select {
		case <-sig:
		case <-time.After(idle):
			return
		}
	}
}

// Settle drops what is still on its way from before the measurement.
func (s *Stream) Settle() int {
	time.Sleep(300 * time.Millisecond)
	s.Flush()
	s.Quiet(300*time.Millisecond, 5*time.Second)
	return s.Len()
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

// tempDir makes a folder under /private/tmp, so its path has no symlink.
func tempDir(name string) string {
	d, err := os.MkdirTemp("/private/tmp", "s7-"+name+"-")
	check(err)
	return d
}

func write(path, content string) {
	check(os.WriteFile(path, []byte(content), 0o644))
}

func appendTo(path, content string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	check(err)
	_, err = f.WriteString(content)
	check(err)
	check(f.Close())
}

func mkdir(parts ...string) string {
	d := filepath.Join(parts...)
	check(os.MkdirAll(d, 0o755))
	return d
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2f", float64(d.Microseconds())/1000) }

// pct returns "p50 / p95 / p99 / max" in milliseconds.
func pct(ds []time.Duration) string {
	if len(ds) == 0 {
		return "- | - | - | -"
	}
	slices.Sort(ds)
	at := func(p float64) time.Duration { return ds[min(len(ds)-1, int(p*float64(len(ds))))] }
	return fmt.Sprintf("%s | %s | %s | %s", ms(at(0.50)), ms(at(0.95)), ms(at(0.99)), ms(ds[len(ds)-1]))
}

func jitter(lo, hi time.Duration) { time.Sleep(lo + rand.N(hi-lo)) }

func table(head ...string) {
	fmt.Println()
	fmt.Println("| " + strings.Join(head, " | ") + " |")
	fmt.Println("|" + strings.Repeat("---|", len(head)))
}

func row(cells ...any) {
	s := make([]string, len(cells))
	for i, c := range cells {
		s[i] = fmt.Sprint(c)
	}
	fmt.Println("| " + strings.Join(s, " | ") + " |")
}

var groups = map[string]func(){
	"latency":  latencyGroup,
	"coalesce": coalesceGroup,
	"loss":     lossGroup,
	"rename":   renameGroup,
	"barrier":  barrierGroup,
	"history":  historyGroup,
	"paths":    pathsGroup,
	"ops":      opsGroup,
	"mount":    mountGroup,
	"kqueue":   kqueueGroup,
	"idle":     idleGroup,
	"outside":  outsideGroup,
	"traces":   tracesGroup,
	"history2": history2Group,
}

func main() {
	group := flag.String("group", "", "probe group to run")
	child := flag.String("idle-child", "", "internal: idle measurement of a tree")
	flag.StringVar(&traceDir, "traces", "traces", "folder the traces group writes to")
	stream := flag.Bool("stream", false, "internal: the idle child opens a stream")
	flag.Parse()
	if *child != "" {
		idleChild(*child, *stream)
		return
	}
	f, ok := groups[*group]
	if !ok {
		fmt.Fprintln(os.Stderr, "unknown group", *group)
		os.Exit(2)
	}
	start := time.Now()
	fmt.Printf("\n## %s\n", *group)
	f()
	fmt.Printf("\n_%s took %.0f s_\n", *group, time.Since(start).Seconds())
}
