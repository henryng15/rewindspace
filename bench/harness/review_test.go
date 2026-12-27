package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henryng15/rewindspace/internal/proto"
)

// The rates divide by the in-scope bytes, not by the corpus bytes
// (engineering standards section 3.3).
func TestSetRatesUseScopeBytes(t *testing.T) {
	m := Metrics{IngestTimeS: 2, StoreBytes: 25 * mib}
	m.setRates(100 * mib)
	if m.IngestMiBS != 50 || m.StoreRatio != 0.25 {
		t.Errorf("ingest_mib_s %v, store_ratio %v; want 50 and 0.25", m.IngestMiBS, m.StoreRatio)
	}
}

func TestStateError(t *testing.T) {
	for _, state := range []string{proto.StateProtected, proto.StateCatchingUp, proto.StateDegraded} {
		if err := stateError(proto.WorkspaceStatusResult{State: state}); err != nil {
			t.Errorf("%s: %v", state, err)
		}
	}
	st := proto.WorkspaceStatusResult{State: proto.StateUnprotected, Reasons: []proto.StatusReason{{Cause: "unsupported_filesystem"}, {Cause: "key_file"}}}
	err := stateError(st)
	if err == nil || !strings.Contains(err.Error(), "unsupported_filesystem") || !strings.Contains(err.Error(), "key_file") {
		t.Errorf("unprotected gave %v, want an error naming its causes", err)
	}
}

func TestDirtyFromStatus(t *testing.T) {
	for in, want := range map[string]bool{
		"":                                  false,
		"?? notes.txt\n?? bench/x.md\n":     false,
		" M internal/store/pack.go\n":       true,
		"M  docs/x.md\n":                    true,
		"?? internal/daemon/extra.go\n":     true,
		"?? notes.txt\n?? cmd/rws/new.go\n": true,
		"R  a.go -> b.go\n":                 true,
	} {
		if got := dirtyFromStatus(in); got != want {
			t.Errorf("dirtyFromStatus(%q) = %v, want %v", in, got, want)
		}
	}
}

// An id that is not a plain name never reaches a path, so a bad
// corpora file cannot make fetch remove anything outside the cache.
func TestCorpusIDValidated(t *testing.T) {
	const rest = "git_url = \"u\"\ngit_commit = \"0123456789abcdef0123456789abcdef01234567\"\nfiles = 1\nbytes = 1\n"
	for _, id := range []string{"..", "../x", "a/b", ".hidden", "-x", "a b"} {
		if got, err := parseCorpora(strings.NewReader("[[corpus]]\nid = \"" + id + "\"\n" + rest)); err == nil {
			t.Errorf("id %q accepted: %+v", id, got)
		}
	}
	cache := t.TempDir()
	victim := filepath.Join(filepath.Dir(cache), "victim.json")
	writeFile(t, victim, "keep")
	t.Cleanup(func() { os.Remove(victim) })
	c := Corpus{ID: "../../victim", GitURL: "file:///nonexistent", GitCommit: "0123456789abcdef0123456789abcdef01234567", Files: 1, Bytes: 1}
	if _, err := fetch(c, cache); err == nil {
		t.Error("fetch with id ../../victim: no error")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Errorf("file outside the cache touched: %q, %v", b, err)
	}
}
