//go:build darwin && cgo

package macos

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// tempRoot is a temporary folder in the form FSEvents reports: $TMPDIR is
// behind the /var symlink.
func tempRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func TestStreamDelivers(t *testing.T) {
	root, second := tempRoot(t), tempRoot(t)
	s, err := Open([]string{root, second}, 10*time.Millisecond, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() }) // also when a wait below fails
	records := make(chan Record, 1024)
	done := make(chan error, 1)
	go func() {
		for {
			got, err := s.Read()
			if err != nil {
				done <- err
				return
			}
			for _, r := range got {
				records <- r
			}
		}
	}()
	// want waits for a record of path that has flag and the inode.
	want := func(op, path string, flag uint32, ino uint64) {
		t.Helper()
		var seen []Record
		timeout := time.After(10 * time.Second)
		for {
			select {
			case r := <-records:
				if r.Path == path && r.Flags&flag != 0 && r.Flags&ItemIsFile != 0 && r.Inode == ino && r.ID != 0 {
					return
				}
				seen = append(seen, r)
			case <-timeout:
				t.Fatalf("%s: no record of %s with flag %#x and inode %d; got %+v", op, path, flag, ino, seen)
			}
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	f, err := os.Create(a)
	must(err)
	ino := inode(t, a)
	want("create", a, ItemCreated, ino)
	_, err = f.WriteString("content")
	must(err)
	must(f.Close())
	want("write and close", a, ItemModified, ino)
	must(os.Rename(a, b))
	want("rename, old path", a, ItemRenamed, ino)
	want("rename, new path", b, ItemRenamed, ino)
	must(os.Remove(b))
	want("delete", b, ItemRemoved, ino)

	other := filepath.Join(second, "sync")
	must(os.WriteFile(other, []byte("x"), 0o600))
	want("second path", other, ItemCreated, inode(t, other))

	must(s.Close())
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("Read after Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Read still blocks after Close")
	}
}

// TestStreamCloseRace closes streams while their callbacks run. Half of the
// streams are closed after the first delivery, half at a random moment.
func TestStreamCloseRace(t *testing.T) {
	root := tempRoot(t)
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			p := filepath.Join(root, strconv.Itoa(i%100))
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Error(err)
				return
			}
			if i%3 == 0 {
				if err := os.Remove(p); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	defer func() {
		close(stop)
		writer.Wait()
	}()

	before, _ := goroutines()
	for i := range 100 {
		s, err := Open([]string{root}, 0, 8)
		if err != nil {
			t.Fatal(err)
		}
		first := make(chan struct{})
		var readers sync.WaitGroup
		readers.Add(1)
		go func() {
			defer readers.Done()
			var once sync.Once
			for {
				if _, err := s.Read(); err != nil {
					return
				}
				once.Do(func() { close(first) })
			}
		}()
		if i%2 == 0 {
			select {
			case <-first:
			case <-time.After(10 * time.Second):
				t.Fatal("no delivery")
			}
		} else {
			time.Sleep(rand.N(5 * time.Millisecond))
		}
		var closers sync.WaitGroup
		for range 2 {
			closers.Add(1)
			go func() {
				defer closers.Done()
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			}()
		}
		closers.Wait()
		readers.Wait()
		if !deleted(s) {
			t.Fatal("the cgo handle outlived Close")
		}
	}
	// A goroutine that has just finished may still be counted.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		n, stacks := goroutines()
		if n <= before {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines, %d before:\n%s", n, before, stacks)
		}
	}
}

// goroutines counts the goroutines that run or wait in Go code, and returns
// all stacks. It leaves out the one the runtime keeps for each C thread that
// has called into Go: dispatch brings new threads as it likes.
func goroutines() (int, string) {
	buf := make([]byte, 1<<20)
	stacks := string(buf[:runtime.Stack(buf, true)])
	n := 0
	for g := range strings.SplitSeq(stacks, "\n\n") {
		if !strings.Contains(g, "locked to thread]:\nruntime.goexit(") {
			n++
		}
	}
	return n, stacks
}

// deleted reports whether the stream's cgo handle was deleted.
func deleted(s *Stream) (ok bool) {
	defer func() { ok = recover() != nil }()
	s.handle.Value()
	return false
}

func TestOpenRejects(t *testing.T) {
	dir := tempRoot(t)
	if _, err := Open(nil, 0, 1); err == nil {
		t.Error("Open with no paths succeeded")
	}
	if _, err := Open([]string{dir}, 0, 0); err == nil {
		t.Error("Open with no queue succeeded")
	}
}
