package capture

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"testing/fstest"
)

// TestCaseRenameTombstone: names are looked up exactly (phase 1 macOS plan,
// section 2.3), so after a rename that only changes case the old path is
// gone for every lookup, also on a case-insensitive volume.
func TestCaseRenameTombstone(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "one")
	put(t, h.root, "dir/f", "two")
	h.durable("a.txt", 1)
	h.durable("dir/f", 2)
	rename(t, filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "A.txt"))
	rename(t, filepath.Join(h.root, "dir"), filepath.Join(h.root, "Dir"))
	scope := scopeFor(t, h.root)

	for _, old := range []string{"a.txt", "dir/f"} {
		if _, _, err := LstatBorn(h.root, old); !gone(err) {
			t.Errorf("LstatBorn(%q) = %v, want gone", old, err)
		}
		res, err := ReadFile(h.root, old, func(r io.Reader) ([32]byte, error) {
			_, err := io.Copy(io.Discard, r)
			return [32]byte{}, err
		})
		if err != nil || res.Status != ReadVanished {
			t.Errorf("ReadFile(%q) = %+v, %v, want vanished", old, res, err)
		}
		// A scan asked for the old name finds nothing under it.
		sub, err := Scan(h.root, scope, old, h.tab)
		if err != nil {
			t.Fatal(err)
		}
		if len(sub.Changes) != 1 || sub.Changes[0].Kind != ChangeDeleted || sub.Changes[0].Path != old {
			t.Errorf("Scan(%q) changes = %+v, want the deletion of %q", old, sub.Changes, old)
		}
	}

	res, err := Scan(h.root, scope, ".", h.tab)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Scanned(Work{Kind: WorkScan, Path: "."}, res, nil)
	var got []string
	for _, w := range h.w.got {
		switch w.Kind {
		case WorkTombstone:
			got = append(got, "tombstone "+w.Path)
		case WorkRead:
			got = append(got, "read "+w.Path)
		}
	}
	h.w.got = nil
	slices.Sort(got)
	want := []string{"read A.txt", "read Dir/f", "tombstone a.txt", "tombstone dir/f"}
	if !slices.Equal(got, want) {
		t.Errorf("offered %q, want %q", got, want)
	}
	if _, err := os.Lstat(filepath.Join(h.root, "A.txt")); err != nil {
		t.Fatal(err)
	}
}

// TestSecretCase: on macOS secret patterns ignore case (spec 1.4, decision
// G8); on Linux they do not.
func TestSecretCase(t *testing.T) {
	fold := runtime.GOOS == "darwin"
	off := newScope(t, fstest.MapFS{}, nil, false)
	on := newScope(t, fstest.MapFS{}, nil, true)
	for name, rule := range map[string]string{
		".ENV":                  ".env",
		".Env.local":            ".env.*",
		"sub/Server.PEM":        "*.pem",
		"a.Key":                 "*.key",
		"ID_RSA":                "id_rsa*",
		"Id_Ed25519.pub":        "id_ed25519*",
		"b.P12":                 "*.p12",
		"Credentials.JSON":      "credentials*.json",
		".NpmRC":                ".npmrc",
		".PYPIRC":               ".pypirc",
		".git/hooks/ID_RSA":     "id_rsa*",
		".git/refs/heads/A.KEY": "",
	} {
		want, wantOn := Decision{}, Decision{}
		if fold && rule != "" {
			want = Decision{Class: ExcludedSecret, Rule: rule, Secret: true}
			wantOn = Decision{Rule: rule, Secret: true}
		}
		if got := off.Decide(name, false); got != want {
			t.Errorf("Decide(%q) = %+v, want %+v", name, got, want)
		}
		if got := on.Decide(name, false); got != wantOn {
			t.Errorf("opted in: Decide(%q) = %+v, want %+v", name, got, wantOn)
		}
	}
}
