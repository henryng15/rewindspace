package daemon

// This file is workspace.report (T1.5.9, P1-FR-92): the Protection Report.
// It only reads, so it works while paused and on kept history (T1.2.17
// group A). Its coverage comes from one walk of the workspace, bounded in
// time like the walk of workspace.probe, compared with the Path State
// Table of the running capture; the gaps and the last durable time come
// from the database.

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// reportBudget bounds the walk of workspace.report, and reportGapWindow is
// what its gap list covers. reportBudget is a var so tests can cut the
// walk short.
var reportBudget = 2 * time.Second

const reportGapWindow = 7 * 24 * time.Hour

// protectGitDirRule is the rule that excludes the root .git/ when
// protectGitDir is false (spec 1.5), as the exclude engine names it.
const protectGitDirRule = "rewindspace.protectGitDir"

// reportWalk is what the walk of workspace.report found.
type reportWalk struct {
	inScope, protected int64
	excluded           []proto.ReportExclusion
	oversize           []proto.ReportFile
	oversizeTotal      int64
	partial            bool
}

// walkReport walks the workspace at root as scope decides, for at most
// budget, without following symlinks or entering a folder out of scope.
// It reads each directory probeBatch entries at a time and checks the
// clock between batches, as the walk of workspace.probe does. It counts
// the in-scope files and symlinks, of those the ones whose stat tuple is
// that of their last durable version in table (when table is not nil),
// what is out of scope by class and rule, and the regular files over
// maxBytes. Git object files are not counted: Git protection links them
// (spec 1.5). partial is set when it stops at the budget or cannot read
// a folder.
func walkReport(root string, scope *capture.Scope, protectGitDir bool, maxBytes int64, table *capture.Table, budget time.Duration) reportWalk {
	var w reportWalk
	deadline := time.Now().Add(budget)
	type key struct{ class, rule string }
	excl := map[key]*proto.ReportExclusion{}
	out := func(class, rule string) *proto.ReportExclusion {
		k := key{class, rule}
		if excl[k] == nil {
			excl[k] = &proto.ReportExclusion{Class: class, Rule: rule}
		}
		return excl[k]
	}
	keepLargest := func() {
		slices.SortFunc(w.oversize, func(a, b proto.ReportFile) int {
			return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.Path, b.Path))
		})
		w.oversize = w.oversize[:min(len(w.oversize), proto.ReportMaxItems)]
	}
	pending := []string{"."}
walk:
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		f, err := os.Open(filepath.Join(root, filepath.FromSlash(dir)))
		if err != nil {
			w.partial = true // an unreadable folder: its content is not counted
			continue
		}
		for {
			if time.Now().After(deadline) {
				f.Close()
				w.partial = true
				break walk
			}
			entries, err := f.ReadDir(probeBatch)
			for _, d := range entries {
				rel := path.Join(dir, d.Name())
				switch {
				case d.IsDir():
					if rel == ".git" && !protectGitDir {
						out(capture.ExcludedUser.String(), protectGitDirRule).Folders++
						continue
					}
					switch dec := scope.Decide(rel, true); dec.Class {
					case capture.InScope:
						pending = append(pending, rel)
					case capture.GitObjects:
					default:
						out(dec.Class.String(), dec.Rule).Folders++
					}
				case d.Type().IsRegular() || d.Type()&fs.ModeSymlink != 0:
					switch dec := scope.Decide(rel, false); dec.Class {
					case capture.InScope:
						info, err := d.Info()
						if err != nil {
							continue // removed meanwhile
						}
						if info.Mode().IsRegular() && info.Size() > maxBytes {
							w.oversizeTotal++
							w.oversize = append(w.oversize, proto.ReportFile{Path: rel, Size: info.Size()})
							if len(w.oversize) >= 2*proto.ReportMaxItems {
								keepLargest()
							}
							continue
						}
						w.inScope++
						if table != nil {
							e, ok := table.Lookup(rel)
							if ok && e.Version != 0 && (e.State == capture.PathClean || e.State == capture.PathDurable) &&
								e.Stat == statFromInfo(info) {
								w.protected++
							}
						}
					case capture.GitObjects:
					default:
						out(dec.Class.String(), dec.Rule).Files++
					}
				}
				// Devices, sockets and pipes are never in scope (spec 1.1).
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					w.partial = true
				}
				break
			}
		}
		f.Close()
	}
	keepLargest()
	if w.oversize == nil {
		w.oversize = []proto.ReportFile{}
	}
	w.excluded = []proto.ReportExclusion{}
	for _, e := range excl {
		w.excluded = append(w.excluded, *e)
	}
	slices.SortFunc(w.excluded, func(a, b proto.ReportExclusion) int {
		return cmp.Or(cmp.Compare(a.Class, b.Class), cmp.Compare(a.Rule, b.Rule))
	})
	return w
}

// statFromInfo is the stat tuple of an lstat result, as the scanner takes
// it.
func statFromInfo(info fs.FileInfo) capture.Stat {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return capture.Stat{}
	}
	return capture.Stat{Mode: st.Mode, Size: st.Size, MtimeNs: st.Mtim.Nano(), CtimeNs: st.Ctim.Nano(), Inode: st.Ino}
}

// reportInput is what the report of a running capture reads from it.
type reportInput struct {
	root          string
	scope         *capture.Scope
	protectGitDir bool
	maxBytes      int64
	table         *capture.Table // nil while paused
	unwatched     []string
	backlog       []store.Gap // closed gaps not stored yet
}

// report is workspace.report.
func (r *registry) report(ctx context.Context, p proto.WorkspaceReportParams) (proto.WorkspaceReportResult, *rpcError) {
	var none proto.WorkspaceReportResult
	// The registry lock covers the checks and what is read from the
	// capture, not the walk or the queries.
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	var in *reportInput
	if c := r.captures[p.WorkspaceID]; rerr == nil && c != nil {
		st, srerr := r.stateLocked(ctx, p.WorkspaceID)
		if srerr != nil {
			meta.Close()
			rerr = srerr
		} else {
			in = &reportInput{root: c.root, maxBytes: st.settings.MaxFileSizeMiB << 20, unwatched: c.watcher.UnwatchedDirs()}
			c.mu.Lock()
			in.scope, in.protectGitDir = c.scope, c.protectGitDir
			c.mu.Unlock()
			if !c.idle && c.pausedAt.Load() == 0 {
				in.table = c.table
			}
			c.status.mu.Lock()
			in.backlog = slices.Clone(c.status.backlog)
			c.status.mu.Unlock()
		}
	}
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()

	var res proto.WorkspaceReportResult
	var err error
	if res.LastDurableMS, err = meta.LastVersionMS(ctx); err != nil {
		r.log.Error("workspace.report failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	since := time.Now().Add(-reportGapWindow).UnixMilli()
	gaps, total, err := meta.GapsSince(ctx, since, proto.ReportMaxGaps)
	if err != nil {
		r.log.Error("workspace.report failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	if in != nil {
		for _, g := range in.backlog {
			if g.ToMS >= since {
				gaps = append(gaps, g)
				total++
			}
		}
	}
	slices.SortStableFunc(gaps, func(a, b store.Gap) int { return cmp.Compare(b.FromMS, a.FromMS) })
	res.Gaps, res.GapsTotal = make([]proto.ReportGap, 0, len(gaps)), total
	for _, g := range gaps[:min(len(gaps), proto.ReportMaxGaps)] {
		res.Gaps = append(res.Gaps, proto.ReportGap{FromMS: g.FromMS, ToMS: g.ToMS, Scope: g.Scope, Reason: g.Reason})
	}

	if in != nil {
		w := walkReport(in.root, in.scope, in.protectGitDir, in.maxBytes, in.table, reportBudget)
		cov := &proto.ReportCoverage{
			InScope: w.inScope, Excluded: w.excluded, MaxFileBytes: in.maxBytes,
			Oversize: w.oversize, OversizeTotal: w.oversizeTotal,
			Unwatched:      in.unwatched[:min(len(in.unwatched), proto.ReportMaxItems)],
			UnwatchedTotal: int64(len(in.unwatched)), Partial: w.partial,
		}
		if cov.Unwatched == nil {
			cov.Unwatched = []string{}
		}
		if in.table != nil {
			cov.Protected = &w.protected
		}
		res.Coverage = cov
	}
	return res, nil
}
