// Package capture turns workspace changes into stored versions. This file
// holds the exclude engine: which paths of a workspace are in scope
// (docs/01-protection-guarantees.md sections 1.3 and 1.4).
package capture

import (
	"fmt"
	"io/fs"
	"path"
	"runtime"
	"slices"
	"strings"
)

// Class says why a path is or is not captured into the general store.
type Class int

const (
	// InScope paths are captured (subject to the size limit, spec 1.1).
	InScope Class = iota
	// ExcludedDefault paths are under a default exclude of spec 1.3.
	ExcludedDefault
	// ExcludedUser paths match a rewindspace.exclude rule.
	ExcludedUser
	// ExcludedSecret paths match a secret pattern of spec 1.4 and the user
	// has not opted in to protecting secret files.
	ExcludedSecret
	// GitObjects paths are the immutable object files of the workspace's
	// .git/ and of its submodule Git directories, routed to Git
	// protection (spec 1.5, LinkGitObject) instead of the general store.
	// Whether they are protected depends on Git protection (P1-FR-07):
	// they are L0 when the store is on another filesystem.
	GitObjects
	// Unsupported paths are in an unsupported subtree (spec 6.3, T1.2.16):
	// at or below a mount point inside the workspace whose filesystem type
	// is not on the allow-list (Mounts.Unsupported). Nothing there is
	// watched, scanned or captured. Its Rule is the filesystem type.
	Unsupported
)

// String returns a stable id for the class.
func (c Class) String() string {
	switch c {
	case InScope:
		return "in_scope"
	case ExcludedDefault:
		return "excluded_default"
	case ExcludedUser:
		return "excluded_user"
	case ExcludedSecret:
		return "excluded_secret"
	case GitObjects:
		return "git_objects"
	case Unsupported:
		return "unsupported_subtree"
	}
	return fmt.Sprintf("class(%d)", int(c))
}

// Decision is the engine's answer for one path.
type Decision struct {
	Class Class
	// Rule is the rule that decided: a pattern of the spec 1.3 table, a
	// rewindspace.exclude entry as configured, or a spec 1.4 secret
	// pattern. Status and the protection report count excluded paths by
	// Class and Rule (P1-FR-92). For an in-scope secret file it is the
	// secret pattern; for any other in-scope path it is empty.
	Rule string
	// Secret is true when the path matches a secret pattern, also when
	// the user opted in and the path is in scope (its diffs are redacted
	// and it is never exported, spec 1.4).
	Secret bool
}

// defaultRule is one directory row of the spec 1.3 table.
type defaultRule struct {
	rule string
	// marker, when set, is the file that positively identifies the
	// directory; sibling says whether it sits next to the directory
	// rather than inside it. An empty marker means "always".
	marker  string
	sibling bool
}

// defaultDirs maps a directory name to its spec 1.3 row. Names match at
// any depth and case-sensitively, like the rest of the engine on Linux.
var defaultDirs = map[string]defaultRule{
	"node_modules":  {rule: "node_modules/"},
	".venv":         {rule: ".venv/", marker: "pyvenv.cfg"},
	"venv":          {rule: "venv/", marker: "pyvenv.cfg"},
	"env":           {rule: "env/", marker: "pyvenv.cfg"},
	"__pycache__":   {rule: "__pycache__/"},
	".pytest_cache": {rule: ".pytest_cache/"},
	".mypy_cache":   {rule: ".mypy_cache/"},
	".ruff_cache":   {rule: ".ruff_cache/"},
	"target":        {rule: "target/", marker: "Cargo.toml", sibling: true},
	".next":         {rule: ".next/"},
	".turbo":        {rule: ".turbo/"},
	".nuxt":         {rule: ".nuxt/"},
	".parcel-cache": {rule: ".parcel-cache/"},
	".gradle":       {rule: ".gradle/"},
}

// The rules of the spec 1.3 row for Git objects: the objects/** of the
// root .git/, and of each submodule Git directory under .git/modules/ or,
// for a submodule checked out in a linked worktree, under
// .git/worktrees/<id>/modules/. They are anchored at the workspace root, so the .git/ of a nested
// repository outside .git/ stays in the general store.
const (
	gitObjectsRule    = ".git/objects/**"
	subObjectsRule    = ".git/modules/**/objects/**"
	wtObjectsRule     = ".git/worktrees/*/modules/**/objects/**"
	protectGitDirRule = "rewindspace.protectGitDir"
)

// versionedObjects are the small text files under objects/ that are
// versioned like other mutable .git/ files (spec 1.5).
var versionedObjects = []string{"info/alternates", "info/packs"}

// secretPatterns are the spec 1.4 patterns, in spec order. They match the
// name of a file (not a directory) at any depth.
var secretPatterns = []string{
	".env", ".env.*", "*.pem", "*.key", "id_rsa*", "id_ed25519*",
	"*.p12", "credentials*.json", ".npmrc", ".pypirc",
}

// userRule is one compiled rewindspace.exclude entry (gitignore syntax).
type userRule struct {
	text    string // the entry as configured, reported as Decision.Rule
	negate  bool
	dirOnly bool
	// base rules have no slash except a trailing one: they match the
	// last path segment at any depth. Other rules are anchored at the
	// workspace root and match segment by segment.
	base bool
	segs []string // path.Match patterns; "**" is a globstar segment
}

// Scope decides which paths of one workspace are in scope. It is safe for
// concurrent use: Decide only reads it and the filesystem.
type Scope struct {
	fsys           fs.FS
	rules          []userRule
	protectSecrets bool
	protectGitDir  bool
	mounts         Mounts
}

// Mounts are the mount points inside a workspace, from its mount table
// (spec 6.3, T1.2.16). Paths are slash-separated and relative to the
// workspace root. The maps are only read once given to WithMounts.
type Mounts struct {
	// Unsupported maps the folder of each mount of a refused type to its
	// filesystem type: an unsupported subtree. "." is the root itself,
	// which makes every path of the workspace unsupported.
	Unsupported map[string]string
	// Supported holds the folders of the other mounts. A scan enters a
	// folder that is the root of a mount only when it is one of them, so a
	// mount made since the mount table was last read is not entered.
	Supported map[string]bool
	// Since maps the folder of each mount point, "." included, to the id
	// of the newest version stored when the mount was first seen there. A
	// known path below one whose latest version is not newer was captured
	// before that mount hid it: a scan that does not find it keeps it and
	// gives it no tombstone, since it was not deleted (spec 6.3). Every
	// mount point at or above the path counts, not only the deepest: a
	// mount that a later mount on a folder above it covers is still
	// listed, and the later mount hides its files (T1.2.21).
	Since map[string]int64
	// IDs maps "." and the folder of each supported mount point to the id
	// of the mount there (mountinfo, statx STATX_MNT_ID). The reader
	// refuses a file of a mount that is not on its path here
	// (Scope.ReadFile). Without "." the reader checks nothing.
	IDs map[string]int
}

// WithMounts returns a copy of s with the mount points m in place of
// those s had.
func (s *Scope) WithMounts(m Mounts) *Scope {
	c := *s
	c.mounts = m
	return &c
}

// unsupported returns the filesystem type of segs when it is the folder of
// an unsupported subtree, or any path while the root is one.
func (s *Scope) unsupported(segs []string) (string, bool) {
	if len(s.mounts.Unsupported) == 0 {
		return "", false
	}
	if typ, ok := s.mounts.Unsupported["."]; ok {
		return typ, true // every path is in it
	}
	typ, ok := s.mounts.Unsupported[strings.Join(segs, "/")]
	return typ, ok
}

// rootUnsupported reports whether the root itself is an unsupported
// subtree.
func (s *Scope) rootUnsupported() bool {
	_, ok := s.mounts.Unsupported["."]
	return ok
}

// hiders returns the mount points of Mounts.Since at or above rel whose
// Since is not below version: each may hide the known path rel, whose
// latest version has the id version. A negative version is the
// placeholder of a rename that has not committed yet (Scheduler.landFile):
// its version will be newer than every mount seen before the rename
// committed, so nothing hides it (issue #208). A mount the poll finds
// between the commit and Complete can take that version into its Since;
// a scan in that window then gives the hidden target a tombstone, which
// the reconcile after the unmount makes good (phase 1, Not closed).
func (s *Scope) hiders(rel string, version int64) []string {
	if len(s.mounts.Since) == 0 || version < 0 {
		return nil
	}
	var out []string
	for d := rel; ; d = path.Dir(d) {
		if w, ok := s.mounts.Since[d]; ok && version <= w {
			out = append(out, d)
		}
		if d == "." {
			return out
		}
	}
}

// HidesKnown reports whether a mount point of s may hide the known path
// rel, whose latest version has the id version, as a scan judges it
// (Mounts.Since). A path with no version is not known.
func (s *Scope) HidesKnown(rel string, version int64) bool {
	return version != 0 && len(s.hiders(rel, version)) > 0
}

// Mounts returns the mount points of s.
func (s *Scope) Mounts() Mounts { return s.mounts }

// NewScope returns the engine for a workspace. fsys is the workspace root
// (os.DirFS(root)); positive identification reads marker files from it.
// exclude holds the rewindspace.exclude entries, one gitignore pattern
// each, added to the defaults: they exclude more but never re-include
// what a default or the secret policy excludes. protectSecrets is the
// user's answer to the secret prompt; an unanswered prompt is false.
// protectGitDir is rewindspace.protectGitDir (spec 1.5): false excludes
// every file under the root .git/ with the rule rewindspace.protectGitDir,
// while the directories of .git/ stay in scope, so the watcher keeps
// watching them and Git operations are still detected (git_op).
// An entry that is not a valid pattern is an error that names it.
func NewScope(fsys fs.FS, exclude []string, protectSecrets, protectGitDir bool) (*Scope, error) {
	s := &Scope{fsys: fsys, protectSecrets: protectSecrets, protectGitDir: protectGitDir}
	for _, e := range exclude {
		r, ok, err := compileRule(e)
		if err != nil {
			return nil, fmt.Errorf("capture: exclude rule %q: %w", e, err)
		}
		if ok {
			s.rules = append(s.rules, r)
		}
	}
	return s, nil
}

// Decide returns the decision for rel, a slash-separated path relative to
// the workspace root that satisfies fs.ValidPath. isDir says whether rel
// is a directory; a symlink is not one, since links are never followed
// (spec 1.1). A path under an excluded directory gets that directory's
// decision, as gitignore does: nothing inside it can be re-included.
func (s *Scope) Decide(rel string, isDir bool) Decision {
	if rel == "." || rel == "" {
		return Decision{}
	}
	segs := strings.Split(rel, "/")
	for i := 1; i < len(segs); i++ {
		if d := s.decideOne(segs[:i], true); d.Class != InScope {
			return d
		}
	}
	return s.decideOne(segs, isDir)
}

// decideOne decides the path segs on its own, ignoring its ancestors.
// A file under the root .git/ is first checked for protectGitDir and then
// for being a Git object. Defaults come next, outside .git/ only, then the
// secret policy, then user rules, and last the unsupported subtrees: a
// rule that excludes such a folder wins, so it is excluded and not
// unsupported (spec 6.3). A default whose marker file is inside the folder
// is not checked there, since nothing in an unsupported subtree is read.
func (s *Scope) decideOne(segs []string, isDir bool) Decision {
	n := len(segs)
	fsType, fenced := s.unsupported(segs)
	// Inside the root .git/ the default directory rules do not apply, and
	// the secret patterns do not apply to the names that Git chooses, under
	// the refs/, logs/ and objects/ of a Git directory and under the refs/
	// and logs/ of a linked worktree (spec 1.3, owner decisions of
	// 2026-12-25 on issues #97 and #110).
	inGit := segs[0] == ".git" && n > 1
	gitNamed := false
	if inGit && !isDir {
		if !s.protectGitDir {
			return Decision{Class: ExcludedUser, Rule: protectGitDirRule}
		}
		var rule string
		rule, gitNamed = s.gitObject(segs)
		if rule != "" {
			return Decision{Class: GitObjects, Rule: rule}
		}
	}
	if isDir && !inGit {
		if r, ok := defaultDirs[segs[n-1]]; ok && (!fenced || r.marker == "" || r.sibling && !s.rootUnsupported()) && s.identified(segs, r) {
			return Decision{Class: ExcludedDefault, Rule: r.rule}
		}
	}
	var secret string
	if !isDir && !gitNamed {
		secret = secretPattern(segs[n-1])
		if secret != "" && !s.protectSecrets {
			return Decision{Class: ExcludedSecret, Rule: secret, Secret: true}
		}
	}
	if r := s.lastMatch(segs, isDir); r != nil && !r.negate {
		return Decision{Class: ExcludedUser, Rule: r.text, Secret: secret != ""}
	}
	if fenced {
		return Decision{Class: Unsupported, Rule: fsType}
	}
	return Decision{Rule: secret, Secret: secret != ""}
}

// gitObject returns the rule that sends the file segs, under the root
// .git/, to Git protection, or "" when it is versioned; named says that
// the file is under the refs/, logs/ or objects/ of a Git directory, or the
// refs/ or logs/ of a linked worktree (worktrees/<id>/ of a Git
// directory), where Git chooses the names. It walks down from
// the root .git/ one Git directory at a time: in a Git directory, objects/
// holds its objects, refs/ and logs/ hold no Git directory, and any other
// entry may hold a submodule Git directory (spec 1.3), except at the root,
// where only modules/ and worktrees/<id>/modules/ may.
func (s *Scope) gitObject(segs []string) (rule string, named bool) {
	rule = gitObjectsRule
	for b := 1; b < len(segs)-1; {
		// segs[:b] is a Git directory and the file is below segs[b].
		switch segs[b] {
		case "objects":
			if slices.Contains(versionedObjects, strings.Join(segs[b+1:], "/")) {
				return "", true
			}
			return rule, true
		case "refs", "logs":
			return "", true
		case "worktrees":
			if len(segs) > b+3 && (segs[b+2] == "refs" || segs[b+2] == "logs") {
				return "", true
			}
		}
		first := b + 1
		if b == 1 { // the root
			switch {
			case segs[1] == "modules": // .git/modules/<name>/...
				first, rule = 3, subObjectsRule
			case segs[1] == "worktrees" && len(segs) > 4 && segs[3] == "modules":
				first, rule = 5, wtObjectsRule // .git/worktrees/<id>/modules/<name>/...
			default:
				return "", false
			}
		}
		// The shallowest Git directory below segs[b] that holds the file.
		next := 0
		for k := first; k < len(segs)-1; k++ {
			if s.isGitDir(segs[:k]) {
				next = k
				break
			}
		}
		if next == 0 {
			return "", false
		}
		b = next
	}
	return "", false
}

// isGitDir is Git's is_git_directory test (spec 1.3): the directory segs
// holds HEAD, objects/ and refs/. A file that cannot be read does not
// count.
func (s *Scope) isGitDir(segs []string) bool {
	if s.fsys == nil {
		return false
	}
	dir := path.Join(segs...)
	head, err := fs.Stat(s.fsys, path.Join(dir, "HEAD"))
	if err != nil || head.IsDir() {
		return false
	}
	for _, d := range []string{"objects", "refs"} {
		if fi, err := fs.Stat(s.fsys, path.Join(dir, d)); err != nil || !fi.IsDir() {
			return false
		}
	}
	return true
}

// identified reports whether the directory segs is positively identified
// as r. A marker that cannot be read (missing, permission denied) does
// not identify it, so the directory stays in scope.
func (s *Scope) identified(segs []string, r defaultRule) bool {
	if r.marker == "" {
		return true
	}
	if s.fsys == nil {
		return false
	}
	dir := path.Join(segs...)
	if r.sibling {
		dir = path.Dir(dir)
	}
	fi, err := fs.Stat(s.fsys, path.Join(dir, r.marker))
	return err == nil && !fi.IsDir()
}

// secretPattern returns the first secret pattern that matches name, or "".
// On macOS the patterns, all in lower case, ignore the case of name (spec
// 1.4).
func secretPattern(name string) string {
	if runtime.GOOS == "darwin" {
		name = strings.ToLower(name)
	}
	for _, p := range secretPatterns {
		if ok, _ := path.Match(p, name); ok {
			return p
		}
	}
	return ""
}

// lastMatch returns the last user rule that matches segs, as gitignore
// does, or nil.
func (s *Scope) lastMatch(segs []string, isDir bool) *userRule {
	for i := len(s.rules) - 1; i >= 0; i-- {
		r := &s.rules[i]
		if r.dirOnly && !isDir {
			continue
		}
		var ok bool
		if r.base {
			ok, _ = path.Match(r.segs[0], segs[len(segs)-1])
		} else {
			ok = matchSegs(r.segs, segs)
		}
		if ok {
			return r
		}
	}
	return nil
}

// matchSegs matches path segments against pattern segments. A "**"
// segment matches zero or more segments, except at the end of the
// pattern, where it matches one or more ("abc/**" matches what is inside
// abc, not abc itself). It runs in O(len(pat) * len(segs)): a table row
// per pattern segment, built from the end, says which suffixes of segs
// the rest of the pattern matches.
func matchSegs(pat, segs []string) bool {
	n := len(segs)
	// next[j] reports whether pat[i+1:] matches segs[j:]; cur is the row
	// for pat[i:]. The row for the empty pattern matches only segs[n:].
	next := make([]bool, n+1)
	cur := make([]bool, n+1)
	next[n] = true
	for i := len(pat) - 1; i >= 0; i-- {
		switch {
		case pat[i] == "**" && i == len(pat)-1:
			for j := range cur {
				cur[j] = j < n
			}
		case pat[i] == "**":
			cur[n] = next[n]
			for j := n - 1; j >= 0; j-- {
				cur[j] = next[j] || cur[j+1]
			}
		default:
			cur[n] = false
			for j := n - 1; j >= 0; j-- {
				ok := next[j+1]
				if ok {
					ok, _ = path.Match(pat[i], segs[j])
				}
				cur[j] = ok
			}
		}
		cur, next = next, cur
	}
	return next[0]
}

// compileRule parses one gitignore line. ok is false for a blank line or
// a comment.
func compileRule(line string) (r userRule, ok bool, err error) {
	r.text = line
	p := trimTrailingSpaces(line)
	if p == "" || p[0] == '#' {
		return r, false, nil
	}
	if p[0] == '!' {
		r.negate = true
		p = p[1:]
	}
	if strings.HasSuffix(p, "/") {
		r.dirOnly = true
		p = p[:len(p)-1]
	}
	if p == "" {
		return r, false, nil
	}
	if strings.Contains(p, "/") {
		p = strings.TrimPrefix(p, "/")
		for _, seg := range strings.Split(p, "/") {
			// Consecutive globstars mean the same as one.
			if seg == "**" && len(r.segs) > 0 && r.segs[len(r.segs)-1] == "**" {
				continue
			}
			r.segs = append(r.segs, seg)
		}
	} else {
		r.base = true
		r.segs = []string{p}
	}
	for i, seg := range r.segs {
		if seg == "**" {
			continue
		}
		seg = bangClass(seg)
		if _, err := path.Match(seg, ""); err != nil {
			return r, false, err
		}
		r.segs[i] = seg
	}
	return r, true, nil
}

// trimTrailingSpaces drops trailing spaces that are not escaped with a
// backslash, as Git does.
func trimTrailingSpaces(s string) string {
	end := -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			if end < 0 {
				end = i
			}
		case '\\':
			i++
			end = -1
		default:
			end = -1
		}
	}
	if end >= 0 {
		return s[:end]
	}
	return s
}

// bangClass rewrites the gitignore class negation "[!...]" to the
// "[^...]" that path.Match understands.
func bangClass(seg string) string {
	if !strings.Contains(seg, "[!") {
		return seg
	}
	var b strings.Builder
	inClass := false
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c == '\\' && i+1 < len(seg):
			b.WriteByte(c)
			i++
			c = seg[i]
		case !inClass && c == '[':
			inClass = true
			b.WriteByte(c)
			if i+1 < len(seg) && seg[i+1] == '!' {
				i++
				c = '^'
			} else {
				continue
			}
		case inClass && c == ']':
			inClass = false
		}
		b.WriteByte(c)
	}
	return b.String()
}

// mountPoint reports whether rel is the folder of a supported mount that
// a scan may enter.
func (s *Scope) mountPoint(rel string) bool { return s.mounts.Supported[rel] }

// gitContentOut reports whether segs is the root .git/ or below it while
// protectGitDir is false: no file there is in scope, so a scan does not
// enter the .git/ folder and status does not count its folders as
// unreadable or unwatched (spec 1.5 and 2.2), though the watcher still
// watches and retries it for git_op. A .git that is a file stays in
// scope: callers test it only for folders.
func (s *Scope) gitContentOut(segs []string) bool {
	return !s.protectGitDir && segs[0] == ".git"
}
