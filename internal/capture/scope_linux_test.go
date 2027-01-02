package capture

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestWalkRealTree walks a real directory the way initial ingest does,
// pruning excluded directories, and counts excluded paths by rule
// (P1-FR-92). Positive identification reads the real filesystem. Linux
// only: its names differ only by case, which APFS takes as one name.
func TestWalkRealTree(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"src/main.rs", "Cargo.toml", "target/debug/app",
		".venv/pyvenv.cfg", ".venv/lib/x.py", "env/config.yaml",
		"web/node_modules/a/index.js", "web/node_modules/b/index.js", "web/dist/app.js",
		".env", "config/.env.local", "notes/a.log", "notes/keep.log",
		".git/HEAD", ".git/objects/pack/pack-1.pack", "Node_Modules/x",
	} {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A symlink is recorded as a link and never followed (spec 1.1), so a
	// link named like a default directory is an in-scope file.
	if err := os.Symlink("web/node_modules", filepath.Join(root, "node_modules")); err != nil {
		t.Fatal(err)
	}

	fsys := os.DirFS(root)
	s := newScope(t, fsys, []string{"*.log", "!keep.log"}, false)
	var inScope []string
	excluded := map[string]int{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		dec := s.Decide(p, d.IsDir())
		switch {
		case dec.Class != InScope:
			excluded[dec.Class.String()+" "+dec.Rule]++
			if d.IsDir() {
				return fs.SkipDir
			}
		case !d.IsDir():
			inScope = append(inScope, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantIn := []string{
		".git/HEAD", "Cargo.toml", "Node_Modules/x", "env/config.yaml",
		"node_modules", "notes/keep.log", "src/main.rs", "web/dist/app.js",
	}
	if !slices.Equal(inScope, wantIn) {
		t.Errorf("in scope = %q, want %q", inScope, wantIn)
	}
	wantEx := map[string]int{
		"excluded_default target/":       1,
		"excluded_default .venv/":        1,
		"excluded_default node_modules/": 1,
		"excluded_secret .env":           1,
		"excluded_secret .env.*":         1,
		"excluded_user *.log":            1,
		"git_objects .git/objects/**":    1,
	}
	if !maps.Equal(excluded, wantEx) {
		t.Errorf("excluded by rule = %v, want %v", excluded, wantEx)
	}
}
