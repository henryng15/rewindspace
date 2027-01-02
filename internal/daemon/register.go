package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/doctor"
	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// Names inside $DATA_DIR (docs/02-architecture.md section 4).
const (
	storeFileName = "store.toml"
	storeNewName  = "store.toml.new"     // store initialisation step 2
	storeTmpName  = "store.toml.new.tmp" // the temp file of step 2
	workspacesDir = "workspaces"
	newPrefix     = ".new-" // workspaces/.new-<id>: a registration or a purge in progress
)

// probeBudget bounds the walk of workspace.probe, probeBatch is how many
// entries of a directory it reads at a time, and probeNow is its clock.
// Vars so tests can cut the walk short.
var (
	probeBudget = 2 * time.Second
	probeBatch  = 256
	probeNow    = time.Now
)

// registry registers workspaces in the store at dataDir (T1.2.13,
// docs/02-architecture.md section 4 "Identifiers and initialisation").
type registry struct {
	// recovered is how the capture starts of this daemon ended the
	// interrupted restores, for restore.list; guarded by mu (T1.7.12).
	recovered map[recoveredKey]proto.RestoreRecovered

	dataDir string // $DATA_DIR; empty when it cannot be found
	kc      store.Keychain
	log     *slog.Logger

	// tmpDir holds the temp files of object.read, $STATE_DIR/tmp; empty
	// when it is not known (T1.4.7).
	tmpDir string
	// holdRead is a seam for tests: object.read calls it with the context
	// of its read once it holds the store, before it reads.
	holdRead func(context.Context)
	// tempMu makes object.read write its temp files one at a time, so
	// their cap holds.
	tempMu sync.Mutex

	// Seams for tests: the mount table, the root of /proc for the watch
	// count, and the uid and pid whose watches count.
	readMounts func() ([]mounts.Mount, error)
	procFS     fs.FS
	// listRoot lists a root, to see that the daemon may read it, and
	// cloudDirs are the cloud folders, which are not registered and which
	// no capture enters. Both are set on macOS only (spec 6.3 and 7), and
	// are seams for tests.
	listRoot  func(string) error
	cloudDirs []string
	access    folderAccess
	// awaiting holds the workspaces awaitAccess waits for, and stopping is
	// set when the daemon stops; both guarded by mu.
	awaiting map[string]bool
	stopping bool
	uid, pid int

	// mu makes registrations run one at a time, so two calls for one
	// root get one id. It guards loaded, roots, refused, unreadable and
	// states.
	mu     sync.Mutex
	loaded bool              // the store was opened: .new-* removed, roots read
	roots  map[string]string // workspace root -> workspace id
	// refused is set while the store is not used because it failed the
	// permission check (P1-FR-81, permissions.go) at daemon start or at
	// the last registration: no capture runs, and the methods that load a
	// workspace state refuse with store_permissions.
	refused error
	// states holds the loaded state of workspaces, by id (settings.go).
	// A re-register drops its entry, so the next use reads the new
	// protect_secrets from the database.
	states map[string]*wsState
	// unreadable holds the ids of workspaces whose database exists but
	// cannot be read or gives no root. Their roots are unknown, so no new root registers
	// while one is left (docs/02-architecture.md section 4, Lookup).
	unreadable []string
	// unregistered holds the workspaces unregistered with their history
	// kept (T1.2.17), id -> root. They are out of roots for good.
	unregistered map[string]string
	// captures holds the running capture of each registered workspace,
	// by id (capture.go).
	captures map[string]*wsCapture
	// swapping is set, under mu, while a pause or a resume replaces a
	// running capture: the daemon does not stop, and records no gap for it.
	swapping bool
	// resuming is set, under mu, while a resume starts the capture again.
	resuming bool
	// starting is set, under mu, while the daemon starts the captures of
	// the registered workspaces: only then are interrupted restores
	// resumed (restore.go).
	starting bool
	// captureErrs holds why the last start of a capture failed, by id.
	captureErrs map[string]error
	// unreadableCount is len(unreadable), for the status of the captures,
	// which does not take mu.
	unreadableCount atomic.Int32
	// notify sends status.changed to the connected clients (server.go).
	notify atomic.Pointer[func(proto.StatusChangedParams)]
	// notifyRisky sends action.risky to the connected clients (server.go,
	// risky.go).
	notifyRisky atomic.Pointer[func(proto.ActionRiskyParams)]
	// purgeTokens are the confirmations history.purge.prepare gave and
	// no history.purge used yet (purge.go).
	purgeTokens []purgeToken
	// holdWork is a seam for tests: a capture worker calls it before it
	// carries out a work item.
	holdWork func(context.Context, capture.Work)
	// holdRefresh is a seam for tests: refresh calls it after it has read
	// the scans in progress and the scheduler's counts.
	holdRefresh func()
	// holdLink is a seam for tests: the linker calls it before it links a
	// Git object file.
	holdLink func(context.Context, string)
	// failPut is a seam for tests: an error it returns for a path is the
	// store failing to write that file's content.
	failPut func(string) error
	// failScan is a seam for tests: an error it returns for a folder is
	// the barrier's scan of it failing.
	failScan func(string) error
	// silentWrites is capture.SilentWrites, and holdFullScan a seam for
	// tests: it runs after the walk of a periodic scan.
	silentWrites bool
	holdFullScan func()
	// fullScanAfter, set by a test, is the clock of the periodic scan.
	fullScanAfter func(time.Duration) <-chan time.Time
	// holdMark is a seam for tests: a barrier calls it between listing
	// the folders without a watch and taking its mark.
	holdMark func()
	// holdMarked is a seam for tests: a barrier calls it after taking its
	// mark.
	holdMarked func()
	// holdRelieve is a seam for tests: a run of the quota policy that
	// acts calls it first, with the run's context.
	holdRelieve func(context.Context)
	// holdScrub is a seam for tests: each run of the scrubber calls it
	// first, with the run's context (scrub.go).
	holdScrub func(context.Context)
	// scrubPace is a seam for tests: when set, the scrubber paces its
	// reads with it instead of the read rate limit.
	scrubPace func(context.Context, int64) error
	// clock is the trusted point of the clocks (quota.go), set at daemon
	// start and shared by every capture.
	clock trustedClock
	// mountStop stops the poll of the mount table (mounts.go), which the
	// first capture starts; nil while it does not run. Guarded by mu.
	// mountPoke asks the poll to read the table at once (barriers).
	mountStop chan struct{}
	mountPoke chan struct{}
	// fakeMountIDs is a seam for tests: the ids of the table of readMounts
	// are made up, so the reader does not check them.
	fakeMountIDs bool
	// res are the resource limits of the daemon (resources.go).
	res *resources
	// plans are the restore plans of restore.plan and restore.undo, and
	// notifyRestore sends restore.progress to the connected clients
	// (restore_ipc.go).
	plans     restorePlans
	summaries summaryCache          // the protection summaries of timeline.list
	fills     sync.WaitGroup        // background fills of summaryCache
	holdFill  func(context.Context) // tests: called as a fill starts
	// fillCtx is the context of the fills, which stop cancels.
	fillCtx    context.Context
	fillCancel context.CancelFunc
	// gcRuns holds the storage.gc runs, by workspace id (storage.go); a
	// purge stops a run before it removes the store. Guarded by mu.
	gcRuns map[string]*storageRun
	// notifyGC sends storage.gc.finished to the connected clients.
	notifyGC      atomic.Pointer[func(proto.StorageGCFinishedParams)]
	notifyRestore atomic.Pointer[func(proto.RestoreProgressParams)]
	// holdRestore is a seam for tests: a restore that restore.apply
	// started calls it, with the capture's context, once it is recorded
	// as applying.
	holdRestore func(context.Context)
}

func newRegistry(dataDir string, kc store.Keychain, log *slog.Logger) *registry {
	fillCtx, fillCancel := context.WithCancel(context.Background())
	return &registry{
		fillCtx:      fillCtx,
		fillCancel:   fillCancel,
		dataDir:      dataDir,
		kc:           kc,
		log:          log,
		readMounts:   readMountTable,
		mountPoke:    make(chan struct{}, 1),
		procFS:       os.DirFS("/"),
		listRoot:     listRootCheck,
		cloudDirs:    userCloudDirs(),
		uid:          os.Geteuid(),
		pid:          os.Getpid(),
		res:          newResources(log),
		silentWrites: capture.SilentWrites,
	}
}

// start runs at daemon start, before the socket listens. On a store that
// is not damaged it removes leftover .new-* directories and reads the map
// from root to id. On a damaged store, or one that fails the permission
// check (P1-FR-81), it writes nothing.
func (r *registry) start(ctx context.Context) {
	r.clock.now(wallClock(), bootClock())
	if r.res.started.CompareAndSwap(false, true) {
		go r.watchMemory()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tmpDir != "" {
		// No client reads a temp file of object.read a stopped daemon left.
		if err := cleanObjectTemps(r.tmpDir); err != nil {
			r.log.Warn("cannot remove the temp files left in the runtime directory", "dir", r.tmpDir, "err", err)
		}
	}
	if r.dataDir == "" {
		r.log.Warn("no data directory: workspace registration is not available")
		return
	}
	// A store that cannot be checked is not opened either.
	if err := checkStorePermissions(r.dataDir, r.uid); err != nil {
		r.refuse(err)
		return
	}
	_, reason, err := r.checkStore()
	switch {
	case err != nil:
		r.log.Error("cannot check the store", "data_dir", r.dataDir, "err", err)
	case reason != "":
		r.log.Error("store damaged: not opened, nothing written", "data_dir", r.dataDir, "reason", reason)
	default:
		if err := r.load(ctx); err != nil {
			r.log.Error("cannot open the store", "data_dir", r.dataDir, "err", err)
			return
		}
		r.starting = true
		r.startListings()
		for _, id := range r.roots {
			r.captureRegistered(ctx, id)
		}
		r.starting = false
	}
}

func internalError(err error) *rpcError {
	return &rpcError{Code: proto.CodeInternalError, Message: "Internal error: " + err.Error()}
}

func (r *registry) register(ctx context.Context, p proto.WorkspaceRegisterParams) (proto.WorkspaceRegisterResult, *rpcError) {
	var none proto.WorkspaceRegisterResult
	root, cloud, denied, rerr := r.resolveAccess(p.Root)
	if rerr != nil {
		return none, rerr
	}
	m, _, rerr := r.mountFor(root)
	if rerr != nil {
		return none, rerr
	}
	if reason := refusal(m, cloud); reason != "" {
		return none, &rpcError{
			Code:    proto.CodeUnsupportedFilesystem,
			Message: "unsupported_filesystem",
			Data:    proto.UnsupportedFilesystemData{Root: root, FSType: m.Type, Reason: reason},
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dataDir == "" {
		return none, internalError(errors.New("cannot find the data directory: set HOME or XDG_DATA_HOME"))
	}
	// The permission check runs at every registration (P1-FR-81): a store
	// that fails it stops being used, and one that passes again is opened
	// as at daemon start.
	if err := checkStorePermissions(r.dataDir, r.uid); err != nil {
		if !errors.Is(err, errStorePermissions) {
			return none, r.failed("check the store permissions", err)
		}
		r.refuse(err)
		r.log.Warn("registration refused: store permissions too open", "root", root, "err", err)
		return none, storePermissionsError(err)
	}
	wasRefused := r.refused != nil
	if wasRefused {
		r.log.Info("store permissions fixed: the store is used again", "data_dir", r.dataDir)
		r.refused = nil
	}
	// The store check comes before the lookup, so a registered root on a
	// damaged store is refused too (issue #80).
	present, reason, err := r.checkStore()
	if err != nil {
		return none, r.failed("check the store", err)
	}
	if reason != "" {
		r.log.Warn("registration refused: store damaged", "root", root, "reason", reason)
		return none, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: reason}}
	}
	wasLoaded := r.loaded
	if !present {
		if err := r.initStore(); err != nil {
			return none, r.failed("initialise the store", err)
		}
	}
	if !r.loaded {
		if err := r.load(ctx); err != nil {
			return none, r.failed("open the store", err)
		}
	}
	if !wasLoaded || wasRefused {
		// The store opens as at daemon start: every registered
		// workspace is captured.
		r.startListings()
		for _, id := range r.roots {
			r.captureRegistered(ctx, id)
		}
	}

	if len(r.unreadable) > 0 {
		r.retryUnreadable(ctx)
	}

	if id, ok := r.roots[root]; ok {
		delete(r.states, id)
		err := r.update(ctx, id, root, p.ProtectSecrets)
		if err == nil {
			r.captureRegistered(ctx, id)
			return proto.WorkspaceRegisterResult{WorkspaceID: id}, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return none, r.failed("update the workspace", err)
		}
		// Its database is gone: register the root anew, as the next
		// daemon start would.
		r.log.Warn("workspace database missing, registering the root again", "workspace_id", id, "root", root)
		r.stopCapture(id)
		delete(r.roots, root)
	}
	// A registered root that is denied now was answered above: its status
	// says so.
	if denied {
		return none, folderAccessError(root)
	}
	if len(r.unreadable) > 0 {
		// One of them may hold this root: a new id would be a second one.
		r.log.Warn("registration refused: a workspace database cannot be read or gives no root", "root", root, "unreadable", r.unreadable)
		return none, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: proto.WorkspaceUnreadable}}
	}
	id, err := r.createWorkspace(ctx, root, p.ProtectSecrets)
	if id != "" {
		r.roots[root] = id // the rename was done
	}
	if err != nil {
		return none, r.failed("create the workspace", err)
	}
	r.log.Info("workspace registered", "workspace_id", id, "root", root, "protect_secrets", p.ProtectSecrets)
	r.captureRegistered(ctx, id)
	return proto.WorkspaceRegisterResult{WorkspaceID: id}, nil
}

func (r *registry) failed(what string, err error) *rpcError {
	r.log.Error("registration failed", "step", what, "err", err)
	return internalError(fmt.Errorf("%s: %w", what, err))
}

func (r *registry) probe(ctx context.Context, p proto.WorkspaceProbeParams) (proto.WorkspaceProbeResult, *rpcError) {
	root, cloud, denied, rerr := r.resolveAccess(p.Root)
	if rerr != nil {
		return proto.WorkspaceProbeResult{}, rerr
	}
	m, list, rerr := r.mountFor(root)
	if rerr != nil {
		return proto.WorkspaceProbeResult{}, rerr
	}
	reason := refusal(m, cloud)
	res := proto.WorkspaceProbeResult{FSType: m.Type, Supported: reason == "", Reason: reason}
	if !res.Supported {
		return res, nil
	}
	if denied {
		return proto.WorkspaceProbeResult{}, folderAccessError(root)
	}
	var cloudBelow []string
	for _, rel := range r.cloudBelow(root) {
		cloudBelow = append(cloudBelow, filepath.Join(root, rel))
	}
	est, ids := estimate(root, list, probeBudget, cloudBelow...)
	res.Estimate = &est

	b, err := doctor.UserBudget(r.procFS, r.uid, r.pid)
	if err != nil {
		r.log.Warn("probe: cannot count inotify watches", "err", err)
		return res, nil
	}
	// A directory the daemon watches already is part of InUse (section
	// 5.4); one whose identity is unknown counts as new.
	add := est.Dirs
	for _, w := range ids {
		if b.Daemon[w] {
			add--
		}
	}
	res.Watches = &proto.ProbeWatches{InUse: b.InUse, Max: b.Max, Warn: doctor.OverBudget(b.InUse+add, b.Max)}
	return res, nil
}

// refusal is the copy that says why registration refuses a root on m, or ""
// when it does not (spec 6.3).
func refusal(m mounts.Mount, cloud bool) string {
	switch {
	case m.Class().Refused():
		return m.Reason()
	case cloud:
		return mounts.CloudReason
	}
	return ""
}

// realPath is a var so tests can see where resolveRoot runs.
var realPath = mounts.RealPath

// resolveRoot returns root as an absolute real path, with the names as
// they are on disk: it is the key of the workspace. A path that is not
// absolute or not an existing directory is invalid params.
func resolveRoot(root string) (string, *rpcError) {
	return resolveRootIf(root, func(string) bool { return true })
}

// resolveRootIf is resolveRoot, which reads the names on disk only when
// open says that the folder may be opened. A root that cannot even be
// resolved for lack of permission is given to open as it is.
func resolveRootIf(root string, open func(string) bool) (string, *rpcError) {
	if !filepath.IsAbs(root) {
		return "", invalidParams(fmt.Errorf("root %q is not an absolute path", root))
	}
	real, err := filepath.EvalSymlinks(root)
	var fi fs.FileInfo
	if err == nil {
		fi, err = os.Stat(real)
	}
	if err != nil {
		if errors.Is(err, fs.ErrPermission) && !open(filepath.Clean(root)) {
			return filepath.Clean(root), nil
		}
		return "", invalidParams(fmt.Errorf("root: %w", err))
	}
	if !fi.IsDir() {
		return "", invalidParams(fmt.Errorf("root %s is not a directory", real))
	}
	if !open(real) {
		return real, nil
	}
	if real, err = realPath(real); err != nil {
		return "", invalidParams(fmt.Errorf("root: %w", err))
	}
	return real, nil
}

// mountFor returns the mount that holds root, for the shared classifier
// (T1.2.2), and the whole mount table.
func (r *registry) mountFor(root string) (mounts.Mount, []mounts.Mount, *rpcError) {
	list, err := r.readMounts()
	if err != nil {
		return mounts.Mount{}, nil, internalError(fmt.Errorf("read the mount table: %w", err))
	}
	m, ok := mounts.For(list, root)
	if !ok {
		return mounts.Mount{}, nil, internalError(fmt.Errorf("no mount holds %s", root))
	}
	return m, list, nil
}

// estimate walks the default scope under root with secret files excluded,
// without following symlinks or entering a mount below root, for at most
// budget. It reads each directory probeBatch entries at a time and checks
// the clock between batches, so one huge directory cannot hold it past
// the budget. Partial is set when it stops at the budget, skips a mount
// or cannot read a directory. ids are the identities of the directories
// it counted, where known.
func estimate(root string, list []mounts.Mount, budget time.Duration, skip ...string) (est proto.ProbeEstimate, ids []doctor.Watch) {
	deadline := probeNow().Add(budget)
	nested := map[string]bool{}
	for _, m := range list {
		if d := filepath.Clean(m.Dir); d != root && strings.HasPrefix(d, strings.TrimSuffix(root, "/")+"/") {
			nested[d] = true
		}
	}
	scope, err := capture.NewScope(os.DirFS(root), nil, false, true)
	if err != nil { // only a bad user rule fails, and there is none
		est.Partial = true
		return est, nil
	}
	addDir := func(info fs.FileInfo) {
		est.Dirs++
		if w, ok := doctor.WatchOf(info); ok {
			ids = append(ids, w)
		}
	}
	if info, err := os.Lstat(root); err == nil {
		addDir(info)
	}
	pending := []string{"."} // slash-separated paths relative to root
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		f, err := os.Open(filepath.Join(root, filepath.FromSlash(dir)))
		if err != nil {
			est.Partial = true // an unreadable folder: its content is not counted
			continue
		}
		if capture.DatalessFD(int(f.Fd())) { // not downloaded: not listed
			f.Close()
			est.Partial = true
			continue
		}
		for {
			if probeNow().After(deadline) {
				f.Close()
				est.Partial = true
				return est, ids
			}
			entries, err := f.ReadDir(probeBatch)
			for _, d := range entries {
				rel := path.Join(dir, d.Name())
				switch {
				case d.IsDir():
					if scope.Decide(rel, true).Class != capture.InScope || slices.Contains(skip, filepath.Join(root, rel)) {
						continue
					}
					if nested[filepath.Join(root, filepath.FromSlash(rel))] {
						est.Partial = true // T1.2.16 enters supported mounts
						continue
					}
					if info, err := d.Info(); err == nil {
						addDir(info)
					} else {
						est.Dirs++
					}
					pending = append(pending, rel)
				case d.Type().IsRegular() && scope.Decide(rel, false).Class == capture.InScope:
					if info, err := d.Info(); err == nil { // else removed meanwhile
						est.Files++
						est.Bytes += info.Size()
					}
				}
				// Links, devices, excluded and secret files are not counted.
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					est.Partial = true
				}
				break
			}
		}
		f.Close()
	}
	return est, ids
}

// storeFile is the content of store.toml and store.toml.new.
type storeFile struct {
	Format      int
	StoreID     string
	CreatedAtMS int64
}

var errStoreFileInvalid = errors.New("not a valid store file")

func (f storeFile) encode() []byte {
	return fmt.Appendf(nil, "format = %d\nstore_id = %q\ncreated_at_ms = %d\n", f.Format, f.StoreID, f.CreatedAtMS)
}

// parseStoreFile reads the subset of TOML that encode writes: one
// key = value per line, integers and plain double-quoted strings, blank
// lines and # comments. Unknown keys are ignored. The file is valid when
// format is 1 and store_id is 32 lowercase hex digits; anything else
// matches errStoreFileInvalid.
func parseStoreFile(b []byte) (storeFile, error) {
	var f storeFile
	seen := map[string]bool{}
	for n, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || seen[k] {
			return storeFile{}, fmt.Errorf("%w: line %d", errStoreFileInvalid, n+1)
		}
		seen[k] = true
		var err error
		switch k {
		case "format":
			f.Format, err = strconv.Atoi(v)
		case "store_id":
			if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' || strings.ContainsAny(v[1:len(v)-1], `"\`) {
				err = errors.New("not a plain string")
			}
			f.StoreID = strings.Trim(v, `"`)
		case "created_at_ms":
			f.CreatedAtMS, err = strconv.ParseInt(v, 10, 64)
		}
		if err != nil {
			return storeFile{}, fmt.Errorf("%w: %s: %v", errStoreFileInvalid, k, err)
		}
	}
	if f.Format != 1 {
		return storeFile{}, fmt.Errorf("%w: format %d, want 1", errStoreFileInvalid, f.Format)
	}
	if !ValidHexID(f.StoreID) {
		return storeFile{}, fmt.Errorf("%w: store_id %q is not 32 lowercase hex digits", errStoreFileInvalid, f.StoreID)
	}
	return f, nil
}

func readStoreFile(path string) (storeFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return storeFile{}, err
	}
	f, err := parseStoreFile(b)
	if err != nil {
		return storeFile{}, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// ValidHexID reports whether s is a store or workspace id: 32 lowercase hex
// digits.
func ValidHexID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// newID returns 16 random bytes as 32 lowercase hex digits.
func newID() string {
	var b [16]byte
	rand.Read(b[:]) // never returns an error
	return hex.EncodeToString(b[:])
}

// checkStore reads store.toml. present is false when it is missing and the
// store holds no data, so it can be initialised. reason is set when the
// store is damaged.
func (r *registry) checkStore() (present bool, reason string, err error) {
	id, reason, err := CheckStore(r.dataDir)
	return id != "", reason, err
}

// CheckStore is the store check of architecture section 4 on dataDir
// ($DATA_DIR). It returns the store id of a valid store.toml. Without
// store.toml, id and reason are both empty when the store holds no data
// yet, and reason is proto.StoreTOMLMissing when it does; a store.toml
// that is not valid gives proto.StoreTOMLInvalid. It writes nothing.
func CheckStore(dataDir string) (id, reason string, err error) {
	f, err := readStoreFile(filepath.Join(dataDir, storeFileName))
	switch {
	case err == nil:
		return f.StoreID, "", nil
	case errors.Is(err, errStoreFileInvalid):
		return "", proto.StoreTOMLInvalid, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", "", err
	}
	holds, err := holdsData(dataDir)
	if err != nil {
		return "", "", err
	}
	if holds {
		return "", proto.StoreTOMLMissing, nil
	}
	return "", "", nil
}

// holdsData reports whether the store holds data: workspaces/ has an entry
// other than a .new-* one, or keys/ exists and there is no valid
// store.toml.new (architecture section 4).
func holdsData(dataDir string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(dataDir, workspacesDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), newPrefix) {
			return true, nil
		}
	}
	if _, err := os.Lstat(filepath.Join(dataDir, store.KeysDirName)); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	_, err = readStoreFile(filepath.Join(dataDir, storeNewName))
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errStoreFileInvalid):
		return true, nil
	}
	return false, err
}

// initStore runs the four steps of store initialisation. Each is safe to
// run again after a crash.
func (r *registry) initStore() error {
	if err := mkdirAllSynced(r.dataDir); err != nil {
		return err
	}
	newPath := filepath.Join(r.dataDir, storeNewName)
	tmp := filepath.Join(r.dataDir, storeTmpName)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := readStoreFile(newPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errStoreFileInvalid) {
			return err
		}
		// None yet, or a torn or invalid one: write a new id.
		f = storeFile{Format: 1, StoreID: newID(), CreatedAtMS: time.Now().UnixMilli()}
		if err := writeSynced(tmp, f.encode()); err != nil {
			return err
		}
		if err := os.Rename(tmp, newPath); err != nil {
			return err
		}
		if err := syncDir(r.dataDir); err != nil {
			return err
		}
	}
	if err := failpoint.Inject("register-store-id"); err != nil {
		return err
	}
	_, src, err := store.CreateMasterKey(r.dataDir, f.StoreID, r.kc)
	if err != nil {
		return err
	}
	if src == store.KeyInFile {
		r.log.Warn("no OS keychain: the master key is in a 0600 file", "dir", filepath.Join(r.dataDir, store.KeysDirName))
	}
	if err := failpoint.Inject("register-store-key"); err != nil {
		return err
	}
	if err := os.Rename(newPath, filepath.Join(r.dataDir, storeFileName)); err != nil {
		return err
	}
	if err := syncDir(r.dataDir); err != nil {
		return err
	}
	r.log.Info("store initialised", "data_dir", r.dataDir, "store_id", f.StoreID, "key", src.String())
	return nil
}

// load removes the workspaces/.new-* entries, logging the ones it cannot
// remove, and reads the root of every
// workspace database into the map. A database that exists but cannot be
// read or gives no root goes to unreadable; other entries it cannot use
// are skipped with a log line. Nothing is changed in either.
func (r *registry) load(ctx context.Context) error {
	dir := filepath.Join(r.dataDir, workspacesDir)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	roots := map[string]string{}
	unregistered := map[string]string{}
	var unreadable []string
	removed := false
	for _, e := range entries {
		name, p := e.Name(), filepath.Join(dir, e.Name())
		if strings.HasPrefix(name, newPrefix) {
			// One that cannot be removed now stays for the next start: it
			// is not a workspace, and the others still open.
			if err := os.RemoveAll(p); err != nil {
				r.log.Error("cannot remove an unfinished registration or a purged history", "dir", p, "err", err)
				continue
			}
			removed = true
			r.log.Info("removed an unfinished registration or a purged history", "dir", p)
			continue
		}
		if !e.IsDir() || !ValidHexID(name) {
			r.log.Warn("skipping an entry that is not a workspace", "path", p)
			continue
		}
		root, gone, err := r.readRoot(ctx, p)
		if err != nil {
			r.log.Error("workspace database cannot be read: new roots are refused until it can", "dir", p, "err", err)
			unreadable = append(unreadable, name)
			continue
		}
		if gone {
			unregistered[name] = root
			continue
		}
		r.addRoot(roots, root, name)
	}
	if removed {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	r.roots, r.unregistered, r.unreadable, r.loaded = roots, unregistered, unreadable, true
	r.unreadableCount.Store(int32(len(unreadable)))
	return nil
}

// addRoot maps root to id unless another workspace has it already. An
// empty root is a workspace to skip.
func (r *registry) addRoot(roots map[string]string, root, id string) {
	if root == "" {
		return
	}
	if other, dup := roots[root]; dup {
		r.log.Warn("two workspaces have one root; the first is used", "root", root, "used", other, "skipped", id)
		return
	}
	roots[root] = id
}

// retryUnreadable opens the unreadable workspaces again; those that open
// now join the map.
func (r *registry) retryUnreadable(ctx context.Context) {
	var still []string
	for _, id := range r.unreadable {
		dir := filepath.Join(r.dataDir, workspacesDir, id)
		root, gone, err := r.readRoot(ctx, dir)
		if err != nil {
			still = append(still, id)
			continue
		}
		r.log.Info("workspace database opens again", "dir", dir)
		if gone {
			r.unregistered[id] = root
			continue
		}
		r.addRoot(r.roots, root, id)
	}
	r.unreadable = still
	r.unreadableCount.Store(int32(len(still)))
}

// readRoot returns the root stored in the workspace database in dir,
// reading it without creating or migrating anything (issue #82). It
// returns "" and no error for a workspace without a database, which is
// skipped. Every other database that gives no root is an error: one that
// does not open, is empty, has a schema older than v2 or newer than this
// binary, or has no workspace row or a root that is not an absolute clean
// path (store.ReadWorkspace). Registration writes the
// row before the workspace directory gets its name, so such a database is
// damaged, not new. unregistered is set for a workspace unregistered with
// its history kept (T1.2.17), which never joins the map.
func (r *registry) readRoot(ctx context.Context, dir string) (root string, unregistered bool, err error) {
	info, ok, err := store.ReadWorkspace(ctx, dir)
	if errors.Is(err, fs.ErrNotExist) {
		r.log.Warn("skipping a workspace without a database", "dir", dir)
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, errors.New("workspace database has no workspace row, or its root is not an absolute clean path")
	}
	return info.Root, info.UnregisteredAtMS != 0, nil
}

// update stores protect_secrets of a registered workspace. It fails with
// fs.ErrNotExist when the workspace database is gone.
func (r *registry) update(ctx context.Context, id, root string, protectSecrets bool) error {
	m, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		return err
	}
	err = m.SetWorkspace(ctx, root, protectSecrets)
	if cerr := m.Close(); err == nil {
		err = cerr
	}
	return err
}

// createWorkspace creates a workspace store atomically through
// workspaces/.new-<id>/. It returns the id once the rename is done, also
// when the sync after it fails; on any error before the rename it removes
// the .new-<id> directory.
func (r *registry) createWorkspace(ctx context.Context, root string, protectSecrets bool) (string, error) {
	dir := filepath.Join(r.dataDir, workspacesDir)
	if err := os.Mkdir(dir, 0o700); err == nil {
		if err := syncDir(r.dataDir); err != nil {
			return "", err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	wid := newID()
	tmp := filepath.Join(dir, newPrefix+wid)
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return "", err
	}
	renamed := false
	defer func() {
		if !renamed {
			if rerr := os.RemoveAll(tmp); rerr != nil {
				r.log.Error("cannot remove an unfinished registration", "dir", tmp, "err", rerr)
			}
		}
	}()
	m, err := store.OpenMeta(ctx, tmp)
	if err != nil {
		return "", err
	}
	err = m.SetWorkspace(ctx, root, protectSecrets)
	if cerr := m.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if err := failpoint.Inject("register-workspace-rename"); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(dir, wid)); err != nil {
		return "", err
	}
	renamed = true
	return wid, syncDir(dir)
}

// mkdirAllSynced creates dir and its missing parents with mode 0700, one
// level at a time, and syncs the parent of each directory it creates.
func mkdirAllSynced(dir string) error {
	var missing []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		_, err := os.Stat(d)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := syncDir(filepath.Dir(missing[i])); err != nil {
			return err
		}
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

// writeSynced creates path with mode 0600 holding data and syncs it.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir syncs a directory, so the entries created or renamed in it are
// durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
