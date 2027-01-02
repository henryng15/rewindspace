//go:build linux

package capture

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// check is one path and the decision the engine must give for it.
type check struct {
	rel   string
	isDir bool
	want  Decision
}

func in() Decision                { return Decision{Class: InScope} }
func byDefault(r string) Decision { return Decision{Class: ExcludedDefault, Rule: r} }
func byUser(r string) Decision    { return Decision{Class: ExcludedUser, Rule: r} }
func bySecret(r string) Decision {
	return Decision{Class: ExcludedSecret, Rule: r, Secret: true}
}
func gitObjects() Decision { return Decision{Class: GitObjects, Rule: ".git/objects/**"} }
func subObjects() Decision { return Decision{Class: GitObjects, Rule: ".git/modules/**/objects/**"} }
func byGitDir() Decision   { return Decision{Class: ExcludedUser, Rule: "rewindspace.protectGitDir"} }

func file(rel string, want Decision) check { return check{rel: rel, want: want} }
func dir(rel string, want Decision) check  { return check{rel: rel, isDir: true, want: want} }

func runChecks(t *testing.T, s *Scope, checks []check) {
	t.Helper()
	for _, c := range checks {
		if got := s.Decide(c.rel, c.isDir); got != c.want {
			t.Errorf("Decide(%q, dir=%v) = %+v, want %+v", c.rel, c.isDir, got, c.want)
		}
	}
}

func newScope(t *testing.T, fsys fs.FS, exclude []string, protectSecrets bool) *Scope {
	t.Helper()
	if fsys == nil {
		fsys = fstest.MapFS{}
	}
	s, err := NewScope(fsys, exclude, protectSecrets, true)
	if err != nil {
		t.Fatalf("NewScope(%q): %v", exclude, err)
	}
	return s
}

var dirMode = &fstest.MapFile{Mode: fs.ModeDir | 0o755}

// defaultsFS holds the markers that positive identification looks for.
var defaultsFS = fstest.MapFS{
	".venv/pyvenv.cfg":            {},
	"venv/pyvenv.cfg":             {},
	"env/pyvenv.cfg":              {},
	"app/.venv/pyvenv.cfg":        {},
	"ünï cødé/venv/pyvenv.cfg":    {},
	"plain/env/settings.toml":     {},
	"plain/.venv":                 dirMode,
	"plain/venv/lib/site.py":      {},
	"marker/venv/pyvenv.cfg":      dirMode, // a directory is not the marker
	"deep/env/sub/pyvenv.cfg":     {},      // not directly inside env/
	"Cargo.toml":                  {},
	"target/debug/app":            {},
	"crates/a/Cargo.toml":         {},
	"crates/a/target/debug/a":     {},
	"crates/b/src/lib.rs":         {},
	"crates/b/target/debug/b":     {},
	"java/pom.xml":                {},
	"java/target/classes/A.class": {},
	"inner/target/Cargo.toml":     {}, // inside target/, not a sibling
	"tomldir/Cargo.toml":          dirMode,
	"tomldir/target/x":            {},
	"Case/cargo.toml":             {},
	"Case/target/x":               {},
	"Case/.venv/PYVENV.CFG":       {},
}

func TestDefaultExcludes(t *testing.T) {
	s := newScope(t, defaultsFS, nil, false)
	tests := []struct {
		name   string
		checks []check
	}{
		{"node_modules always", []check{
			dir("node_modules", byDefault("node_modules/")),
			file("node_modules/react/index.js", byDefault("node_modules/")),
			dir("packages/web/node_modules", byDefault("node_modules/")),
			file("packages/web/node_modules/.bin/tsc", byDefault("node_modules/")),
			file("ünï cødé/node_modules/x y.js", byDefault("node_modules/")),
		}},
		{"python caches always", []check{
			dir("__pycache__", byDefault("__pycache__/")),
			file("pkg/__pycache__/mod.cpython-312.pyc", byDefault("__pycache__/")),
			dir(".pytest_cache", byDefault(".pytest_cache/")),
			dir("a/b/.mypy_cache", byDefault(".mypy_cache/")),
			file(".ruff_cache/0.1/x", byDefault(".ruff_cache/")),
		}},
		{"build caches always", []check{
			dir(".next", byDefault(".next/")),
			file("web/.next/cache/x", byDefault(".next/")),
			dir(".turbo", byDefault(".turbo/")),
			dir(".nuxt", byDefault(".nuxt/")),
			dir("app/.parcel-cache", byDefault(".parcel-cache/")),
			dir(".gradle", byDefault(".gradle/")),
		}},
		{"virtualenvs with pyvenv.cfg", []check{
			dir(".venv", byDefault(".venv/")),
			file(".venv/pyvenv.cfg", byDefault(".venv/")),
			file(".venv/lib/python3.12/site-packages/x.py", byDefault(".venv/")),
			dir("venv", byDefault("venv/")),
			dir("env", byDefault("env/")),
			file("env/bin/python", byDefault("env/")),
			dir("app/.venv", byDefault(".venv/")),
			file("ünï cødé/venv/bin/activate", byDefault("venv/")),
		}},
		{"virtualenvs without pyvenv.cfg", []check{
			dir("plain/env", in()),
			file("plain/env/settings.toml", in()),
			dir("plain/.venv", in()),
			dir("plain/venv", in()),
			file("plain/venv/lib/site.py", in()),
			dir("marker/venv", in()),
			dir("deep/env", in()),
			dir("missing/.venv", in()),
		}},
		{"target with a sibling Cargo.toml", []check{
			dir("target", byDefault("target/")),
			file("target/debug/app", byDefault("target/")),
			dir("crates/a/target", byDefault("target/")),
			file("crates/a/target/debug/a", byDefault("target/")),
		}},
		{"target without a sibling Cargo.toml", []check{
			dir("crates/b/target", in()), // a workspace Cargo.toml is not a sibling
			file("crates/b/target/debug/b", in()),
			dir("java/target", in()),
			file("java/target/classes/A.class", in()),
			dir("inner/target", in()),
			dir("tomldir/target", in()),
		}},
		{"names only, not files or other cases", []check{
			file("node_modules", in()),
			file("__pycache__", in()),
			file(".venv", in()),
			file("target", in()),
			dir("Node_Modules", in()),
			dir("node_modules.bak", in()),
			dir("my node_modules", in()),
			dir("__PYCACHE__", in()),
			dir(".NEXT", in()),
			dir("Case/target", in()), // cargo.toml is not Cargo.toml on Linux
			dir("Case/.venv", in()),  // PYVENV.CFG is not pyvenv.cfg
		}},
		{"not excluded by default", []check{
			dir("dist", in()),
			dir("build", in()),
			dir("out", in()),
			dir("data", in()),
			file("dist/app.js", in()),
			file("src/main.go", in()),
			dir(".", in()),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { runChecks(t, s, tt.checks) })
	}
}

func TestUserRules(t *testing.T) {
	tests := []struct {
		name   string
		rules  []string
		checks []check
	}{
		{"name matches at any depth", []string{"*.log"}, []check{
			file("a.log", byUser("*.log")),
			file("x/y/z.log", byUser("*.log")),
			dir("weird.log", byUser("*.log")),
			file("a.log.txt", in()),
			file("a.LOG", in()),
		}},
		{"star does not cross a slash", []string{"src/*.go"}, []check{
			file("src/main.go", byUser("src/*.go")),
			file("src/sub/main.go", in()),
		}},
		{"question mark is one character", []string{"?.txt"}, []check{
			file("a.txt", byUser("?.txt")),
			file("é.txt", byUser("?.txt")),
			file("ab.txt", in()),
			file(".txt", in()),
		}},
		{"character classes", []string{"[a-c].bin", "[!x]y.dat"}, []check{
			file("b.bin", byUser("[a-c].bin")),
			file("d.bin", in()),
			file("zy.dat", byUser("[!x]y.dat")),
			file("xy.dat", in()),
		}},
		{"leading slash anchors to the root", []string{"/build"}, []check{
			dir("build", byUser("/build")),
			file("build", byUser("/build")),
			file("build/out.o", byUser("/build")),
			dir("src/build", in()),
		}},
		{"middle slash anchors to the root", []string{"doc/frotz"}, []check{
			dir("doc/frotz", byUser("doc/frotz")),
			file("doc/frotz/x", byUser("doc/frotz")),
			dir("a/doc/frotz", in()),
		}},
		{"trailing slash matches directories only", []string{"cache/"}, []check{
			dir("cache", byUser("cache/")),
			dir("a/b/cache", byUser("cache/")),
			file("a/cache/x", byUser("cache/")),
			file("cache", in()),
			file("a/cache", in()),
		}},
		{"anchored directory only", []string{"/out/"}, []check{
			dir("out", byUser("/out/")),
			file("out", in()),
			dir("x/out", in()),
		}},
		{"leading double star", []string{"**/foo"}, []check{
			file("foo", byUser("**/foo")),
			dir("a/b/foo", byUser("**/foo")),
			file("a/foo/bar", byUser("**/foo")),
			file("afoo", in()),
		}},
		{"leading double star with path", []string{"**/foo/bar"}, []check{
			file("foo/bar", byUser("**/foo/bar")),
			file("x/y/foo/bar", byUser("**/foo/bar")),
			file("foo/x/bar", in()),
		}},
		{"trailing double star matches inside only", []string{"abc/**", "!abc/keep"}, []check{
			dir("abc", in()),
			file("abc/x", byUser("abc/**")),
			file("abc/d/e/f", byUser("abc/**")),
			file("abc/keep", in()),
			file("x/abc/y", in()),
		}},
		{"middle double star matches zero or more", []string{"a/**/b"}, []check{
			file("a/b", byUser("a/**/b")),
			file("a/x/b", byUser("a/**/b")),
			file("a/x/y/b", byUser("a/**/b")),
			file("a/x/y/c", in()),
			file("z/a/b", in()),
		}},
		{"other double stars are plain stars", []string{"a**z"}, []check{
			file("abcz", byUser("a**z")),
			file("az", byUser("a**z")),
			file("a/z", in()),
		}},
		{"negation re-includes", []string{"*.log", "!keep.log"}, []check{
			file("a.log", byUser("*.log")),
			file("keep.log", in()),
			file("x/keep.log", in()),
		}},
		{"last matching rule wins", []string{"!keep.log", "*.log"}, []check{
			file("keep.log", byUser("*.log")),
		}},
		{"negation cannot re-include under an excluded directory", []string{"logs/", "!logs/keep.log"}, []check{
			file("logs/keep.log", byUser("logs/")),
			file("logs/a.log", byUser("logs/")),
		}},
		{"negation under a directory's contents", []string{"logs/*", "!logs/keep.log"}, []check{
			dir("logs", in()),
			file("logs/a.log", byUser("logs/*")),
			file("logs/keep.log", in()),
		}},
		{"negated directory only", []string{"tmp*", "!tmpdir/"}, []check{
			dir("tmpdir", in()),
			file("tmpdir", byUser("tmp*")),
			file("tmpdir/x", in()),
		}},
		{"comments and blank lines", []string{"", "   ", "#notes", "# x"}, []check{
			file("#notes", in()),
			file("# x", in()),
			file("notes", in()),
		}},
		{"escaped hash and bang", []string{`\#notes`, `\!important`}, []check{
			file("#notes", byUser(`\#notes`)),
			file("!important", byUser(`\!important`)),
			file("important", in()),
		}},
		{"escaped glob characters", []string{`\*.txt`, `a\?`}, []check{
			file("*.txt", byUser(`\*.txt`)),
			file("x.txt", in()),
			file("a?", byUser(`a\?`)),
			file("ab", in()),
		}},
		{"trailing spaces are trimmed", []string{"foo  "}, []check{
			file("foo", byUser("foo  ")),
			file("foo ", in()),
		}},
		{"escaped trailing space is kept", []string{`foo\ `}, []check{
			file("foo ", byUser(`foo\ `)),
			file("foo", in()),
		}},
		{"spaces inside names", []string{"my dir/", "a b.txt"}, []check{
			dir("my dir", byUser("my dir/")),
			file("x/my dir/y z", byUser("my dir/")),
			file("a b.txt", byUser("a b.txt")),
			file("ab.txt", in()),
		}},
		{"unicode is matched byte for byte", []string{"café.txt", "日本/"}, []check{
			file("café.txt", byUser("café.txt")), // NFC, as written
			file("cafe\u0301.txt", in()),         // NFD is another name on Linux
			file("a/日本/b", byUser("日本/")),
		}},
		{"case sensitive on Linux", []string{"Dist/", "*.TMP"}, []check{
			dir("Dist", byUser("Dist/")),
			dir("dist", in()),
			file("a.TMP", byUser("*.TMP")),
			file("a.tmp", in()),
		}},
		{"everything", []string{"**"}, []check{
			file("a", byUser("**")),
			dir("a/b", byUser("**")),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runChecks(t, newScope(t, nil, tt.rules, false), tt.checks)
		})
	}
}

// User rules are added to the defaults (docs/02-architecture.md section 8):
// a negation re-includes only what an earlier user rule excluded.
func TestUserRulesDoNotOverrideDefaults(t *testing.T) {
	s := newScope(t, defaultsFS, []string{
		"!node_modules/", "!target/", "!.venv/", "!.git/objects/**", "!**", "dist/", "*.cfg",
	}, false)
	runChecks(t, s, []check{
		dir("node_modules", byDefault("node_modules/")),
		file("a/node_modules/b.js", byDefault("node_modules/")),
		dir("target", byDefault("target/")),
		dir(".venv", byDefault(".venv/")),
		file(".venv/pyvenv.cfg", byDefault(".venv/")), // the default dir wins over the user's *.cfg
		file(".git/objects/pack/p.pack", gitObjects()),
		dir("dist", byUser("dist/")),
		file("plain/x.cfg", byUser("*.cfg")),
	})
}

var secretNames = []struct{ name, rule string }{
	{".env", ".env"},
	{".env.local", ".env.*"},
	{".env.production", ".env.*"},
	{".env.example", ".env.*"},
	{".env.", ".env.*"},
	{".env.key", ".env.*"}, // the first secret pattern in spec order names it
	{"server.pem", "*.pem"},
	{".pem", "*.pem"},
	{"tls.key", "*.key"},
	{"id_rsa", "id_rsa*"},
	{"id_rsa.pub", "id_rsa*"},
	{"id_ed25519", "id_ed25519*"},
	{"id_ed25519.pub", "id_ed25519*"},
	{"cert.p12", "*.p12"},
	{"credentials.json", "credentials*.json"},
	{"credentials-prod.json", "credentials*.json"},
	{".npmrc", ".npmrc"},
	{".pypirc", ".pypirc"},
	{"ключ.key", "*.key"},
}

func TestSecretFiles(t *testing.T) {
	t.Run("excluded until opted in", func(t *testing.T) {
		s := newScope(t, nil, nil, false)
		for _, n := range secretNames {
			runChecks(t, s, []check{
				file(n.name, bySecret(n.rule)),
				file("config/deep dir/"+n.name, bySecret(n.rule)),
			})
		}
	})
	t.Run("in scope and marked when opted in", func(t *testing.T) {
		s := newScope(t, nil, nil, true)
		for _, n := range secretNames {
			runChecks(t, s, []check{
				file(n.name, Decision{Class: InScope, Rule: n.rule, Secret: true}),
			})
		}
	})
	t.Run("not secrets", func(t *testing.T) {
		for _, protect := range []bool{false, true} {
			s := newScope(t, nil, nil, protect)
			runChecks(t, s, []check{
				file(".envrc", in()),
				file("env", in()),
				file("a.env", in()),
				file(".ENV", in()),
				file("Server.PEM", in()),
				file("ID_RSA", in()),
				file("credentials.yaml", in()),
				file("my-credentials.json", in()),
				file("key", in()),
				file("pem.txt", in()),
				file(".npmrc.bak", in()),
				dir(".env", in()), // a directory is not a secret file
				file(".env/config", in()),
				dir("keys.key", in()),
			})
		}
	})
}

func TestSecretsAndOtherRules(t *testing.T) {
	t.Run("opted out", func(t *testing.T) {
		s := newScope(t, defaultsFS, []string{"!.env", "!*", "*.pem", "cfg/"}, false)
		runChecks(t, s, []check{
			file(".env", bySecret(".env")),   // a negation is not an opt in
			file("a.pem", bySecret("*.pem")), // the secret policy names the reason
			file("cfg/.env", byUser("cfg/")), // an excluded directory wins
			file("node_modules/x/.npmrc", byDefault("node_modules/")),
			file(".venv/.env", byDefault(".venv/")),
		})
	})
	t.Run("opted in", func(t *testing.T) {
		s := newScope(t, defaultsFS, []string{"*.pem", "cfg/"}, true)
		runChecks(t, s, []check{
			file(".env", Decision{Class: InScope, Rule: ".env", Secret: true}),
			file("a.pem", Decision{Class: ExcludedUser, Rule: "*.pem", Secret: true}),
			file("cfg/.env", byUser("cfg/")),
			file("node_modules/.env", byDefault("node_modules/")),
		})
	})
}

func TestInvalidUserRules(t *testing.T) {
	for _, rule := range []string{"[abc", `foo\`, "a/[b/c", "[]"} {
		_, err := NewScope(fstest.MapFS{}, []string{"ok", rule}, false, true)
		if err == nil {
			t.Errorf("NewScope(%q) = nil error, want an error", rule)
			continue
		}
		if !strings.Contains(err.Error(), rule) {
			t.Errorf("NewScope(%q) error %q does not name the rule", rule, err)
		}
	}
}

func TestClassString(t *testing.T) {
	want := map[Class]string{
		InScope:         "in_scope",
		ExcludedDefault: "excluded_default",
		ExcludedUser:    "excluded_user",
		ExcludedSecret:  "excluded_secret",
		GitObjects:      "git_objects",
	}
	for c, w := range want {
		if got := c.String(); got != w {
			t.Errorf("Class(%d).String() = %q, want %q", int(c), got, w)
		}
	}
}

// TestWalkRealTree walks a real directory the way initial ingest does,
// pruning excluded directories, and counts excluded paths by rule
// (P1-FR-92). Positive identification reads the real filesystem.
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

// TestGlobstarCost is a regression test for review finding 1 of PR 43:
// each "**" tried every split point, so a rule with k globstars cost
// about depth^k on a path that almost matches. Matching must stay
// polynomial: the bound is many orders of magnitude above what a
// polynomial matcher needs, and far below what the old one took.
func TestGlobstarCost(t *testing.T) {
	rule := "**/a/**/a/**/a/**/a/**/a/**/b"
	s := newScope(t, nil, []string{rule}, false)
	deep := strings.Repeat("a/", 128)
	checks := []check{
		file(deep+"c", in()),
		file(deep+"b", byUser(rule)),
		dir(deep+"a", in()),
	}
	// The goroutine only decides and sends the results back; the test
	// goroutine compares them, so nothing reports after t.Fatal (issue #45).
	// The channel is buffered, so a slow goroutine never blocks on it.
	results := make(chan []Decision, 1)
	go func() {
		got := make([]Decision, len(checks))
		for i, c := range checks {
			got[i] = s.Decide(c.rel, c.isDir)
		}
		results <- got
	}()
	select {
	case got := <-results:
		for i, c := range checks {
			if got[i] != c.want {
				t.Errorf("Decide(%q, dir=%v) = %+v, want %+v", c.rel, c.isDir, got[i], c.want)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Decide on a depth-128 path with 6 globstars did not finish in 10 s")
	}
}

// Consecutive globstars mean the same as one.
func TestRepeatedGlobstars(t *testing.T) {
	runChecks(t, newScope(t, nil, []string{"a/**/**/b", "x/**/**"}, false), []check{
		file("a/b", byUser("a/**/**/b")),
		file("a/1/2/3/b", byUser("a/**/**/b")),
		file("a/c", in()),
		dir("x", in()),
		file("x/y", byUser("x/**/**")),
	})
}

// A marker that cannot be read does not identify its directory, so the
// directory stays in scope (spec 1.3: excluded only when positively
// identified).
func TestUnreadableMarker(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads the marker whatever its permissions")
	}
	root := t.TempDir()
	venv := filepath.Join(root, ".venv")
	if err := os.MkdirAll(venv, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(venv, 0o600); err != nil { // no search permission
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(venv, 0o755) })
	fsys := os.DirFS(root)
	if _, err := fs.Stat(fsys, ".venv/pyvenv.cfg"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("stat of the marker = %v, want a permission error", err)
	}
	runChecks(t, newScope(t, fsys, nil, false), []check{dir(".venv", in())})
}

// gitFS is a workspace with a root .git/, submodule Git directories in
// the layouts of issue #50, branches whose ref directories look like Git
// directories, and nested repositories outside .git/.
var gitFS = func() fstest.MapFS {
	m := fstest.MapFS{}
	for _, f := range []string{
		".git/HEAD", ".git/config", ".git/index", ".git/packed-refs",
		".git/refs/heads/main", ".git/objects/pack/pack-1.pack",
		// Branches x/HEAD, x/objects/y and x/refs/z: refs/heads/x holds
		// HEAD, objects/ and refs/, as a Git directory does.
		".git/refs/heads/x/HEAD", ".git/refs/heads/x/objects/y", ".git/refs/heads/x/refs/z",
		".git/logs/HEAD", ".git/logs/refs/heads/x/HEAD", ".git/logs/refs/heads/x/objects/y", ".git/logs/refs/heads/x/refs/z",
		// A submodule with a multi-segment name.
		".git/modules/libs/foo/HEAD", ".git/modules/libs/foo/config",
		".git/modules/libs/foo/objects/ab/cdef", ".git/modules/libs/foo/refs/heads/main",
		// A submodule a with a nested submodule b, and the same branches.
		".git/modules/a/HEAD", ".git/modules/a/objects/pack/p.pack", ".git/modules/a/refs/heads/main",
		".git/modules/a/refs/heads/x/HEAD", ".git/modules/a/refs/heads/x/objects/y", ".git/modules/a/refs/heads/x/refs/z",
		".git/modules/a/logs/refs/heads/x/HEAD", ".git/modules/a/logs/refs/heads/x/objects/y", ".git/modules/a/logs/refs/heads/x/refs/z",
		".git/modules/a/modules/b/HEAD", ".git/modules/a/modules/b/objects/12/3456", ".git/modules/a/modules/b/refs/tags/v1",
		// Not a Git directory: no refs/.
		".git/modules/half/HEAD", ".git/modules/half/objects/ab/cdef",
		// A Git directory layout outside .git/modules/.
		".git/other/r/HEAD", ".git/other/r/objects/ab/cdef", ".git/other/r/refs/heads/main",
		// Nested repositories outside .git/.
		"vendor/lib/.git/HEAD", "vendor/lib/.git/objects/ab/cdef", "vendor/lib/.git/objects/pack/p.pack",
		"vendor/lib/.git/refs/heads/main",
		"sub/.git/modules/m/HEAD", "sub/.git/modules/m/objects/pack/p.idx", "sub/.git/modules/m/refs/heads/main",
		"git/objects/pack/p.pack", ".gitignore",
		// A submodule checked out at node_modules/foo, and refs whose
		// names match default and secret rules (spec 1.3).
		".git/modules/node_modules/foo/HEAD", ".git/modules/node_modules/foo/objects/ab/cdef",
		".git/modules/node_modules/foo/refs/heads/main",
		".git/refs/heads/release.key", ".git/refs/heads/id_rsa-rotation", ".git/refs/heads/fix/node_modules/x",
		"vendor/lib/.git/refs/heads/release.key",
		// Files that Git does not name: secret patterns apply to them.
		".git/hooks/id_rsa", ".git/info/deploy.pem", ".git/modules/a/hooks/id_rsa",
		".git/modules/a/logs/refs/heads/release.key",
		// A submodule libs/a, with a nested submodule, checked out inside
		// the linked worktree wt, and a linked worktree of it (issue #110).
		".git/worktrees/wt/HEAD", ".git/worktrees/wt/commondir",
		".git/worktrees/wt/modules/libs/a/HEAD", ".git/worktrees/wt/modules/libs/a/objects/ab/cdef",
		".git/worktrees/wt/modules/libs/a/refs/heads/main",
		".git/worktrees/wt/modules/libs/a/modules/nested/HEAD",
		".git/worktrees/wt/modules/libs/a/modules/nested/objects/ab/cdef",
		".git/worktrees/wt/modules/libs/a/modules/nested/refs/heads/main",
		".git/worktrees/wt/modules/libs/a/worktrees/w2/HEAD",
		// A linked worktree of the submodule a, with a submodule checked
		// out in it, and branches that look like a Git directory.
		".git/modules/a/worktrees/wt/HEAD", ".git/modules/a/worktrees/wt/commondir",
		".git/modules/a/worktrees/wt/refs/bisect/x/HEAD", ".git/modules/a/worktrees/wt/refs/bisect/x/objects/y",
		".git/modules/a/worktrees/wt/refs/bisect/x/refs/z",
		".git/modules/a/worktrees/wt/modules/b/HEAD", ".git/modules/a/worktrees/wt/modules/b/objects/ab/cdef",
		".git/modules/a/worktrees/wt/modules/b/refs/heads/main",
	} {
		m[f] = &fstest.MapFile{}
	}
	return m
}()

// T1.2.14: the objects/** of the root .git/ and of each submodule Git
// directory go to Git protection (spec 1.3 and 1.5), except
// objects/info/alternates and objects/info/packs; the commit-graph files
// are hard-linked with the other objects (issue #50).
func TestGitObjects(t *testing.T) {
	s := newScope(t, gitFS, nil, false)
	for _, tt := range []struct {
		name   string
		checks []check
	}{
		{"pack and loose objects of the root .git/", []check{
			file(".git/objects/pack/pack-1.pack", gitObjects()),
			file(".git/objects/pack/pack-1.idx", gitObjects()),
			file(".git/objects/pack/pack-1.rev", gitObjects()),
			file(".git/objects/pack/tmp_pack_x", gitObjects()),
			file(".git/objects/ab/cdef0123", gitObjects()),
			file(".git/objects/tmp_obj_x", gitObjects()),
			file(".git/objects/incoming-x/pack/p.pack", gitObjects()),
			// Directories stay in scope: the watcher watches them, so new
			// objects are seen.
			dir(".git/objects", in()),
			dir(".git/objects/pack", in()),
			dir(".git/objects/ab", in()),
			dir(".git/objects/info", in()),
		}},
		{"alternates and packs are versioned, commit-graph files hard-linked", []check{
			file(".git/objects/info/alternates", in()),
			file(".git/objects/info/packs", in()),
			file(".git/objects/info/commit-graph", gitObjects()),
			file(".git/objects/info/commit-graphs/commit-graph-chain", gitObjects()),
			file(".git/objects/info/commit-graphs/graph-1a2b.graph", gitObjects()),
			dir(".git/objects/info/commit-graphs", in()),
			file(".git/modules/a/objects/info/alternates", in()),
			file(".git/modules/a/objects/info/packs", in()),
			file(".git/modules/a/objects/info/commit-graph", subObjects()),
			file(".git/modules/a/objects/info/commit-graphs/graph-1.graph", subObjects()),
		}},
		{"mutable files of .git/ are versioned", []check{
			file(".git/HEAD", in()),
			file(".git/config", in()),
			file(".git/index", in()),
			file(".git/packed-refs", in()),
			file(".git/refs/heads/main", in()),
			file(".git/logs/HEAD", in()),
			dir(".git", in()),
		}},
		{"submodule with a multi-segment name", []check{
			file(".git/modules/libs/foo/objects/ab/cdef", subObjects()),
			file(".git/modules/libs/foo/objects/pack/p.pack", subObjects()),
			file(".git/modules/libs/foo/HEAD", in()),
			file(".git/modules/libs/foo/config", in()),
			file(".git/modules/libs/foo/refs/heads/main", in()),
			dir(".git/modules/libs/foo", in()),
			dir(".git/modules/libs/foo/objects", in()),
		}},
		{"nested submodule", []check{
			file(".git/modules/a/objects/pack/p.pack", subObjects()),
			file(".git/modules/a/modules/b/objects/12/3456", subObjects()),
			file(".git/modules/a/modules/b/objects/info/packs", in()),
			file(".git/modules/a/modules/b/HEAD", in()),
			file(".git/modules/a/modules/b/refs/tags/v1", in()),
		}},
		{"branches x/HEAD and x/objects/y are versioned", []check{
			file(".git/refs/heads/x/HEAD", in()),
			file(".git/refs/heads/x/objects/y", in()),
			file(".git/refs/heads/x/refs/z", in()),
			file(".git/logs/refs/heads/x/HEAD", in()),
			file(".git/logs/refs/heads/x/objects/y", in()),
			// No Git directory is found inside the refs/ or logs/ of the
			// submodule a, although refs/heads/x holds HEAD, objects/ and
			// refs/.
			file(".git/modules/a/refs/heads/x/HEAD", in()),
			file(".git/modules/a/refs/heads/x/objects/y", in()),
			file(".git/modules/a/logs/refs/heads/x/objects/y", in()),
		}},
		{"only Git directories under .git/modules/ count", []check{
			file(".git/modules/half/objects/ab/cdef", in()), // no refs/
			file(".git/modules/missing/objects/ab/cdef", in()),
			file(".git/other/r/objects/ab/cdef", in()),
		}},
		{"secret patterns apply in .git/ outside refs/, logs/ and objects/", []check{
			file(".git/hooks/id_rsa", bySecret("id_rsa*")),
			file(".git/info/deploy.pem", bySecret("*.pem")),
			file(".git/modules/a/hooks/id_rsa", bySecret("id_rsa*")),
			file(".git/modules/a/refs/heads/release.key", in()),
			file(".git/modules/a/logs/refs/heads/release.key", in()),
			file(".git/logs/refs/heads/release.key", in()),
		}},
		{"default rules do not apply inside .git/, secret patterns not under refs/", []check{
			file(".git/modules/node_modules/foo/objects/ab/cdef", subObjects()),
			file(".git/modules/node_modules/foo/HEAD", in()),
			dir(".git/modules/node_modules", in()),
			dir(".git/modules/node_modules/foo", in()),
			file(".git/refs/heads/release.key", in()),
			file(".git/refs/heads/id_rsa-rotation", in()),
			file(".git/refs/heads/fix/node_modules/x", in()),
			dir(".git/refs/heads/fix/node_modules", in()),
			// A nested repository follows the normal rules.
			file("vendor/lib/.git/refs/heads/release.key", bySecret("*.key")),
		}},
		{"nested repositories outside .git/ stay in scope", []check{
			file("vendor/lib/.git/objects/ab/cdef", in()),
			file("vendor/lib/.git/objects/pack/p.pack", in()),
			dir("vendor/lib/.git/objects/pack", in()),
			file("sub/.git/modules/m/objects/pack/p.idx", in()),
			file("git/objects/pack/p.pack", in()),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) { runChecks(t, s, tt.checks) })
	}
}

// T1.2.14: with rewindspace.protectGitDir false the content of the root
// .git/ is excluded by the rule rewindspace.protectGitDir (spec 1.5), and
// its directories stay in scope, so the watcher keeps watching .git/ for
// git_op (TestWatcherKeepsGitDirWithoutProtectGitDir).
func TestProtectGitDirFalse(t *testing.T) {
	s, err := NewScope(gitFS, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	runChecks(t, s, []check{
		file(".git/HEAD", byGitDir()),
		file(".git/index", byGitDir()),
		file(".git/refs/heads/main", byGitDir()),
		file(".git/logs/HEAD", byGitDir()),
		file(".git/objects/pack/pack-1.pack", byGitDir()),
		file(".git/objects/info/alternates", byGitDir()),
		file(".git/objects/info/commit-graph", byGitDir()),
		file(".git/modules/a/HEAD", byGitDir()),
		file(".git/modules/a/objects/pack/p.pack", byGitDir()),
		dir(".git", in()),
		dir(".git/refs/heads", in()),
		dir(".git/objects/pack", in()),
		// Nested repositories are not the workspace's .git/.
		file("vendor/lib/.git/HEAD", in()),
		file("vendor/lib/.git/objects/ab/cdef", in()),
		file(".gitignore", in()),
	})
}

// Spec 1.3: inside the root .git/ the default directory rules do not apply.
// rewindspace.exclude rules still do, and so do the secret patterns outside
// the refs/, logs/ and objects/ that Git names.
func TestUserRulesApplyInsideGitDir(t *testing.T) {
	runChecks(t, newScope(t, gitFS, []string{"*.key", "*.pack", ".git/modules/libs/"}, false), []check{
		file(".git/refs/heads/release.key", byUser("*.key")),
		file(".git/modules/libs/foo/objects/ab/cdef", byUser(".git/modules/libs/")),
		// A file pattern does not take an object file from Git protection.
		file(".git/objects/pack/pack-1.pack", gitObjects()),
	})
	// With secret files protected, a secret file in .git/ is in scope and
	// still marked secret.
	runChecks(t, newScope(t, gitFS, nil, true), []check{
		file(".git/hooks/id_rsa", Decision{Rule: "id_rsa*", Secret: true}),
	})
}

// Spec 1.3 (owner decision on issue #97): the secret patterns do not apply
// under the refs/ and logs/ of a linked worktree's Git directory. Its other
// files keep the rule.
func TestLinkedWorktreeRefsAreNotSecret(t *testing.T) {
	runChecks(t, newScope(t, gitFS, nil, false), []check{
		file(".git/worktrees/wt/refs/worktree/release.key", in()),
		file(".git/worktrees/wt/refs/bisect/id_rsa-rotation", in()),
		file(".git/worktrees/wt/logs/refs/worktree/release.key", in()),
		file(".git/worktrees/wt/id_rsa", bySecret("id_rsa*")),
		file(".git/worktrees/wt/info/deploy.pem", bySecret("*.pem")),
		file(".git/worktrees/wt/.env", bySecret(".env")),
		// No refs/ or logs/ of a worktree: here they are the <id> itself.
		file(".git/worktrees/refs/release.key", bySecret("*.key")),
		file(".git/worktrees/logs/release.key", bySecret("*.key")),
		// A nested repository follows the normal rules.
		file("vendor/lib/.git/worktrees/wt/refs/worktree/release.key", bySecret("*.key")),
	})
	runChecks(t, newScope(t, gitFS, []string{"*.key"}, false), []check{
		file(".git/worktrees/wt/refs/worktree/release.key", byUser("*.key")),
	})
}

// Spec 1.3 (owner decision on issue #110): a submodule checked out inside a
// linked worktree and a linked worktree of a submodule follow the rules of
// the other Git directories.
func TestSubmoduleAndWorktreeGitDirs(t *testing.T) {
	wtObjects := Decision{Class: GitObjects, Rule: ".git/worktrees/*/modules/**/objects/**"}
	runChecks(t, newScope(t, gitFS, nil, false), []check{
		// Submodules inside a linked worktree.
		file(".git/worktrees/wt/modules/libs/a/objects/ab/cdef", wtObjects),
		file(".git/worktrees/wt/modules/libs/a/objects/info/alternates", in()),
		file(".git/worktrees/wt/modules/libs/a/refs/heads/release.key", in()),
		file(".git/worktrees/wt/modules/libs/a/logs/refs/heads/release.key", in()),
		file(".git/worktrees/wt/modules/libs/a/config", in()),
		file(".git/worktrees/wt/modules/libs/a/hooks/id_rsa", bySecret("id_rsa*")),
		file(".git/worktrees/wt/modules/libs/a/modules/nested/objects/ab/cdef", wtObjects),
		file(".git/worktrees/wt/modules/libs/a/modules/nested/refs/heads/release.key", in()),
		file(".git/worktrees/wt/modules/libs/a/worktrees/w2/refs/worktree/release.key", in()),
		file(".git/worktrees/wt/modules/libs/a/worktrees/w2/id_rsa", bySecret("id_rsa*")),
		// Linked worktrees of a submodule.
		file(".git/modules/a/worktrees/wt/refs/worktree/release.key", in()),
		file(".git/modules/a/worktrees/wt/logs/refs/worktree/release.key", in()),
		file(".git/modules/a/worktrees/wt/refs/bisect/x/objects/y", in()),
		file(".git/modules/a/worktrees/wt/id_rsa", bySecret("id_rsa*")),
		file(".git/modules/a/worktrees/wt/.env", bySecret(".env")),
		file(".git/modules/a/worktrees/wt/modules/b/objects/ab/cdef", subObjects()),
		file(".git/modules/a/worktrees/wt/modules/b/refs/heads/release.key", in()),
		// No refs/ or logs/ of a worktree: here they are the <id> itself.
		file(".git/modules/a/worktrees/refs/release.key", bySecret("*.key")),
		// A nested repository follows the normal rules.
		file("vendor/lib/.git/modules/a/worktrees/wt/refs/worktree/release.key", bySecret("*.key")),
		file("vendor/lib/.git/worktrees/wt/modules/a/refs/heads/release.key", bySecret("*.key")),
	})
}
