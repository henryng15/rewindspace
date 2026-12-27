package restore

// The restorability of one version, for file.history and object.read
// (T1.4.7, docs/phases/phase-1-workspace-protection.md section 6).

import "github.com/henryng15/rewindspace/internal/store"

// VersionReason says why a restore of the version row (restore.plan of
// the kind file, Planner.File) cannot put back what it recorded, "" when
// it can, from the store alone: the target rule of every plan builder
// (wanted: a missed marker is missed_version, content not readable is
// corrupt), and the retention rule that the undo rule (Restorable,
// RestorableMany) and the checkpoint plans apply too: a version whose next
// version was captured before cutoffMS may have been removed by GC
// (history_expired, section 5.8). next is the next version of its path,
// nil when row is the newest. A tombstone is restorable: its restore
// deletes the path. file.history, object.read and Planner.File use it, so
// they agree.
func VersionReason(row store.HistoryRow, next *store.HistoryRow, cutoffMS int64) Reason {
	if next != nil && next.CapturedAtMS < cutoffMS {
		return HistoryExpired
	}
	_, why := wanted(row)
	return why
}

// RetentionCutoff is the capture time before which a version whose next
// version was captured may have been removed by GC (section 5.8): the
// cutoff of the plan builders for settings s.
func RetentionCutoff(s store.Settings) int64 { return cutoff(s) }
