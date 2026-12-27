//go:build failpoint

package failpoint

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Enabled reports whether failpoints are compiled in (build tag failpoint).
const Enabled = true

// Actions of an armed failpoint.
const (
	Crash = "crash" // kill the process with SIGKILL
	Error = "error" // return an error matching ErrInjected
)

type armed struct {
	action string
	hit    int
}

var (
	mu   sync.Mutex
	arms = map[string]armed{}
	hits = map[string]int{}
)

func init() {
	v := os.Getenv(EnvVar)
	if v == "" {
		return
	}
	parts := strings.Split(v, ":")
	err := fmt.Errorf("want <name>:<action>:<hit>")
	if len(parts) == 3 {
		var hit int
		if hit, err = strconv.Atoi(parts[2]); err == nil {
			err = Set(parts[0], parts[1], hit)
		}
	}
	if err != nil {
		// A test run with a bad failpoint would test nothing: stop.
		fmt.Fprintf(os.Stderr, "%s=%q: %v\n", EnvVar, v, err)
		os.Exit(2)
	}
}

// Set arms failpoint name: its hit-th call from now on, counted from 1,
// takes action (Crash or Error). Later calls pass. It resets the counts.
func Set(name, action string, hit int) error {
	if action != Crash && action != Error {
		return fmt.Errorf("failpoint: unknown action %q", action)
	}
	if hit < 1 {
		return fmt.Errorf("failpoint: hit %d, want 1 or more", hit)
	}
	mu.Lock()
	defer mu.Unlock()
	arms = map[string]armed{name: {action, hit}}
	hits = map[string]int{}
	return nil
}

// Also arms failpoint name as Set does, keeping the failpoints already
// armed and every count, so a test can make two steps fail.
func Also(name, action string, hit int) error {
	if action != Crash && action != Error {
		return fmt.Errorf("failpoint: unknown action %q", action)
	}
	if hit < 1 {
		return fmt.Errorf("failpoint: hit %d, want 1 or more", hit)
	}
	mu.Lock()
	defer mu.Unlock()
	arms[name] = armed{action, hit + hits[name]}
	return nil
}

// Reset disarms every failpoint and clears the counts.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	arms = map[string]armed{}
	hits = map[string]int{}
}

// Hits returns how many times each failpoint was called since the last
// Set or Reset.
func Hits() map[string]int {
	mu.Lock()
	defer mu.Unlock()
	m := make(map[string]int, len(hits))
	for k, v := range hits {
		m[k] = v
	}
	return m
}

// Inject counts a call of failpoint name and takes its action when this
// is the armed hit.
func Inject(name string) error {
	mu.Lock()
	hits[name]++
	a, ok := arms[name]
	fire := ok && hits[name] == a.hit
	mu.Unlock()
	if !fire {
		return nil
	}
	if a.action == Crash {
		p, err := os.FindProcess(os.Getpid())
		if err == nil {
			err = p.Kill()
		}
		if err == nil {
			for { // SIGKILL is on its way; never run the step
				time.Sleep(time.Hour)
			}
		}
		fmt.Fprintf(os.Stderr, "failpoint %s: kill: %v\n", name, err)
		os.Exit(137)
	}
	return fmt.Errorf("%w: %s", ErrInjected, name)
}
