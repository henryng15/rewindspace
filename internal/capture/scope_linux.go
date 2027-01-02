// The parts of the exclude engine that only the scanner and the watcher
// use, which build on Linux only (T1.9.4).

package capture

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
