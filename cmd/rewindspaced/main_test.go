package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestVersionFlag builds the binary with an injected version and checks
// that --version prints it.
func TestVersionFlag(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "rewindspaced")
	build := exec.Command("go", "build", "-o", bin, "-ldflags", "-X main.version=1.2.3-test", ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	out, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("rewindspaced --version: %v\n%s", err, out)
	}
	if got, want := string(out), "rewindspaced 1.2.3-test\n"; got != want {
		t.Errorf("rewindspaced --version printed %q, want %q", got, want)
	}
}
