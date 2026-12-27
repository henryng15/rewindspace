package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// wsState is the in-memory state of one registered workspace that the
// settings feed (T1.2.15): the current settings, the protect_secrets
// answer and the scope built from them. Capture starts with its scope
// and takes every new one (capture.go, T1.2.12).
type wsState struct {
	root           string
	settings       store.Settings
	protectSecrets bool
	scope          *capture.Scope
}

// change is a validated settings.set. apply sets the value in a copy of
// the state. protect is set for protectSecrets, which is stored in
// protect_secrets and not with the other settings; keep is set for a
// value that changes nothing (protectSecrets null).
type change struct {
	apply   func(*wsState)
	protect bool
	keep    bool
}

// parseSetting validates key and value against docs/02-architecture.md
// section 8. Only the Phase 1 keys are accepted, without the rewindspace.
// prefix.
func parseSetting(key string, value json.RawMessage) (change, error) {
	if len(value) == 0 {
		return change{}, fmt.Errorf("settings.set %s: no value", key)
	}
	d := json.NewDecoder(bytes.NewReader(value))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return change{}, fmt.Errorf("settings.set %s: %w", key, err)
	}
	bad := func(want string) (change, error) {
		return change{}, fmt.Errorf("settings.set %s: value %s is not %s", key, value, want)
	}
	boolean := func(set func(*store.Settings, bool)) (change, error) {
		b, ok := v.(bool)
		if !ok {
			return bad("true or false")
		}
		return change{apply: func(st *wsState) { set(&st.settings, b) }}, nil
	}
	count := func(most int64, set func(*store.Settings, int64)) (change, error) {
		n, ok := v.(json.Number)
		if !ok {
			return bad("a whole number")
		}
		i, err := strconv.ParseInt(n.String(), 10, 32)
		if err != nil || i < 1 || i > most {
			return bad(fmt.Sprintf("a whole number from 1 to %d", most))
		}
		return change{apply: func(st *wsState) { set(&st.settings, i) }}, nil
	}
	switch key {
	case "enabled":
		return boolean(func(s *store.Settings, b bool) { s.Enabled = b })
	case "protectGitDir":
		return boolean(func(s *store.Settings, b bool) { s.ProtectGitDir = b })
	case "maxFileSizeMiB":
		return count(store.MaxFileSizeMiB, func(s *store.Settings, i int64) { s.MaxFileSizeMiB = i })
	case "retentionDays":
		return count(math.MaxInt32, func(s *store.Settings, i int64) { s.RetentionDays = i })
	case "riskyAction.minDeletedFiles":
		return count(math.MaxInt32, func(s *store.Settings, i int64) { s.RiskyMinDeletedFiles = i })
	case "riskyAction.minChangedMiB":
		return count(math.MaxInt32, func(s *store.Settings, i int64) { s.RiskyMinChangedMiB = i })
	case "quotaGiB":
		if v == nil { // the default: 5 GiB or 10% of the free space
			return change{apply: func(st *wsState) { st.settings.QuotaGiB = nil }}, nil
		}
		n, ok := v.(json.Number)
		if !ok {
			return bad("a number or null")
		}
		f, err := n.Float64()
		if err != nil || math.IsInf(f, 0) || f <= 0 {
			return bad("a positive number or null")
		}
		return change{apply: func(st *wsState) { st.settings.QuotaGiB = &f }}, nil
	case "exclude":
		list, ok := v.([]any)
		if !ok {
			return bad("an array of strings")
		}
		rules := make([]string, 0, len(list))
		for _, e := range list {
			s, ok := e.(string)
			if !ok {
				return bad("an array of strings")
			}
			rules = append(rules, s)
		}
		if _, err := capture.NewScope(nil, rules, false, true); err != nil {
			return change{}, fmt.Errorf("settings.set exclude: %w", err)
		}
		return change{apply: func(st *wsState) { st.settings.Exclude = rules }}, nil
	case "protectSecrets":
		if v == nil { // not answered yet: the stored answer stays
			return change{keep: true}, nil
		}
		b, ok := v.(bool)
		if !ok {
			return bad("true, false or null")
		}
		return change{apply: func(st *wsState) { st.protectSecrets = b }, protect: true}, nil
	}
	return change{}, fmt.Errorf("settings.set: unknown key %q (the Phase 1 keys of architecture section 8, without the rewindspace. prefix)", key)
}

// setSetting is settings.set (T1.2.15): it validates the key and value,
// writes the workspace row, then replaces the workspace's state with the
// new settings and a scope rebuilt from them. A rejected call changes
// neither.
func (r *registry) setSetting(ctx context.Context, p proto.SettingsSetParams) (proto.SettingsSetResult, *rpcError) {
	var none proto.SettingsSetResult
	if !ValidHexID(p.WorkspaceID) {
		return none, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", p.WorkspaceID))
	}
	c, err := parseSetting(p.Key, p.Value)
	if err != nil {
		return none, invalidParams(err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	cur, rerr := r.stateLocked(ctx, p.WorkspaceID)
	if rerr != nil {
		return none, rerr
	}
	if c.keep {
		return none, nil
	}
	next := *cur
	next.settings.Exclude = slices.Clone(cur.settings.Exclude)
	c.apply(&next)
	if next.scope, err = capture.NewScope(os.DirFS(next.root), next.settings.Exclude, next.protectSecrets, next.settings.ProtectGitDir); err != nil {
		return none, internalError(err)
	}

	m, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, p.WorkspaceID))
	if errors.Is(err, fs.ErrNotExist) {
		// The workspace directory or its database went away after its
		// state was cached: never create a new one (PR #89 review).
		// workspace.register registers such a root anew, under a new id.
		delete(r.states, p.WorkspaceID)
		r.stopCapture(p.WorkspaceID)
		return none, invalidParams(fmt.Errorf("workspace_id %s is not registered: its database is gone", p.WorkspaceID))
	}
	if err != nil {
		return none, r.settingFailed(err)
	}
	if cur.settings.Enabled && !next.settings.Enabled {
		// Refused as a pause is (pause.go): stopping the capture would cut
		// a restore short.
		if rerr := r.restoreRefuses(ctx, m, p.WorkspaceID); rerr != nil {
			m.Close()
			return none, rerr
		}
	}
	if c.protect {
		err = m.SetWorkspace(ctx, next.root, next.protectSecrets)
	} else {
		err = m.SetSettings(ctx, next.settings)
	}
	if cerr := m.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// A COMMIT that returns an error may still have committed: the
		// state is loaded from the database again next time.
		delete(r.states, p.WorkspaceID)
		return none, r.settingFailed(err)
	}
	r.states[p.WorkspaceID] = &next
	r.scopeChanged(p.WorkspaceID, cur, &next)
	if cur.settings.Enabled != next.settings.Enabled {
		// Disabled: the capture is replaced by one that only watches and
		// records nothing; enabled again: by a full one, whose start
		// reconciles (T1.2.23). Disabling first waits, at most the drain
		// bound, until the changes seen so far are read, as a pause does.
		if c := r.captures[p.WorkspaceID]; c != nil && !c.idle && !next.settings.Enabled {
			c.settle() // an idle capture reads nothing, and does not answer the sync
		}
		r.restartCapture(ctx, p.WorkspaceID)
	}
	r.log.Info("setting changed", "workspace_id", p.WorkspaceID, "key", p.Key, "value", string(p.Value))
	return none, nil
}

func (r *registry) settingFailed(err error) *rpcError {
	r.log.Error("settings.set failed", "err", err)
	return internalError(fmt.Errorf("settings: %w", err))
}

// workspaceState returns a copy of the state of workspace id.
func (r *registry) workspaceState(ctx context.Context, id string) (wsState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, rerr := r.stateLocked(ctx, id)
	if rerr != nil {
		return wsState{}, errors.New(rerr.Message)
	}
	return *st, nil
}

// stateLocked returns the state of a registered workspace, loading it from
// its database the first time. An id that is not registered is invalid
// params. r.mu must be held.
func (r *registry) stateLocked(ctx context.Context, id string) (*wsState, *rpcError) {
	if r.dataDir == "" {
		return nil, internalError(errors.New("cannot find the data directory: set HOME or XDG_DATA_HOME"))
	}
	if r.refused != nil {
		return nil, storePermissionsError(r.refused)
	}
	// The store check runs on a cache hit too, so a store that lost its
	// store.toml is refused as workspace.register refuses it (PR #89
	// review).
	present, reason, err := r.checkStore()
	if err != nil {
		return nil, r.settingFailed(err)
	}
	if reason != "" {
		return nil, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: reason}}
	}
	notRegistered := invalidParams(fmt.Errorf("workspace_id %s is not registered", id))
	if !present {
		return nil, notRegistered
	}
	if st, ok := r.states[id]; ok {
		return st, nil
	}
	if !r.loaded {
		if err := r.load(ctx); err != nil {
			return nil, r.settingFailed(err)
		}
	}
	if slices.Contains(r.unreadable, id) {
		return nil, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: proto.WorkspaceUnreadable}}
	}
	root := ""
	for rt, wid := range r.roots {
		if wid == id {
			root = rt
			break
		}
	}
	if root == "" {
		return nil, notRegistered
	}
	// OpenExistingMeta never creates a missing database, and migrates a
	// version 2 one. workspace.register registers a root whose database is
	// gone anew, under a new id.
	m, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, notRegistered
	}
	if err != nil {
		return nil, r.settingFailed(err)
	}
	defer m.Close()
	s, err := m.Settings(ctx)
	if err != nil {
		return nil, r.settingFailed(err)
	}
	info, ok, err := m.Workspace(ctx)
	if err != nil {
		return nil, r.settingFailed(err)
	}
	if !ok {
		return nil, r.settingFailed(errors.New("workspace database has no root"))
	}
	scope, err := capture.NewScope(os.DirFS(root), s.Exclude, info.ProtectSecrets, s.ProtectGitDir)
	if err != nil {
		return nil, r.settingFailed(err)
	}
	st := &wsState{root: root, settings: s, protectSecrets: info.ProtectSecrets, scope: scope}
	if r.states == nil {
		r.states = map[string]*wsState{}
	}
	r.states[id] = st
	return st, nil
}
