package daemon

// Tests of timeline.list (T1.3.6). The workspaces hold no file, so the
// timeline writer (T1.3.7) adds no action of its own.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// seedActions writes three actions, with the ids 1001 to 1003, which the
// timeline writer of a running capture does not reach, into the database
// of workspace id: a
// terminal command whose line holds a fake token, deleting one file; a git
// operation creating one; a checkpoint, started while paused. The labels
// are sealed as the timeline writer seals them.
func seedActions(t *testing.T, r *registry, id string) {
	t.Helper()
	r.mu.Lock()
	labels, err := r.labelCipher(id)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	seal := func(id, kind, seq, at int64, label string) []byte {
		return labels.Seal(store.ActionRow{ID: id, Kind: kind, StartedSeq: seq, StartedAtMS: at}, label)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	token := "ghp_" + strings.Repeat("FAKE0", 8) // joined, so no scanner reads it as a token
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (9001, 'seeded/data.csv', 100001), (9002, 'seeded/new.go', 100003)`, nil},
		{`INSERT INTO versions(path_id, seq, kind, size, captured_at_ms) VALUES (9001, 100001, 0, 4096, 1)`, nil},
		{`INSERT INTO actions(id, kind, started_seq, ended_seq, started_at_ms, ended_at_ms, label) VALUES (1001, 0, 100002, 100002, 2000, 2500, ?)`,
			[]any{seal(1001, 0, 100002, 2000, "gh auth login --with-token "+token)}},
		{`INSERT INTO versions(path_id, seq, kind, captured_at_ms, action_id) VALUES (9001, 100002, 1, 2000, 1001)`, nil},
		{`INSERT INTO actions(id, kind, started_seq, ended_seq, started_at_ms, ended_at_ms, label) VALUES (1002, 1, 100003, 100003, 3000, 3100, ?)`,
			[]any{seal(1002, 1, 100003, 3000, "checkout: moving from main to fix")}},
		{`INSERT INTO versions(path_id, seq, kind, size, captured_at_ms, action_id) VALUES (9002, 100003, 0, 12, 3000, 1002)`, nil},
		{`INSERT INTO actions(id, kind, started_seq, started_at_ms, label) VALUES (1003, 5, 100004, 4000, ?)`,
			[]any{seal(1003, 5, 100004, 4000, "before refactor")}},
		{`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (3500, 4500, 'paused')`, nil},
	} {
		if _, err := db.Exec(q.query, q.args...); err != nil {
			t.Fatalf("%s: %v", q.query, err)
		}
	}
}

func timelineList(t *testing.T, s *server, params string) (proto.TimelineListResult, *rpcError) {
	t.Helper()
	reply := s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"timeline.list","params":` + params + `}`))
	var resp struct {
		Result *proto.TimelineListResult `json:"result"`
		Error  *rpcError                 `json:"error"`
	}
	if err := json.Unmarshal(reply, &resp); err != nil {
		t.Fatalf("reply %s: %v", reply, err)
	}
	if resp.Error != nil {
		return proto.TimelineListResult{}, resp.Error
	}
	if resp.Result == nil {
		t.Fatalf("reply %s has no result", reply)
	}
	return *resp.Result, nil
}

func TestTimelineListOverRPC(t *testing.T) {
	r, id, _ := idle(t)
	seedActions(t, r, id)
	s := newServer("test", r.log, r)

	// A first call starts the background fill of the summaries (T1.4.6).
	if _, rerr := timelineList(t, s, `{"workspace_id":"`+id+`","limit":10}`); rerr != nil {
		t.Fatalf("timeline.list: %+v", rerr)
	}
	r.fills.Wait()
	res, rerr := timelineList(t, s, `{"workspace_id":"`+id+`","limit":2}`)
	if rerr != nil {
		t.Fatalf("timeline.list: %+v", rerr)
	}
	next := int64(100003)
	one, zero := int64(1), int64(0)
	want := proto.TimelineListResult{
		Actions: []proto.TimelineAction{
			{ActionID: 1003, Kind: "manual_checkpoint", Label: "before refactor", StartedSeq: 100004, StartedAtMS: 4000, Paused: true,
				Restorable: &zero},
			{ActionID: 1002, Kind: "git_op", Label: "checkout: moving from main to fix", StartedSeq: 100003, EndedSeq: 100003,
				StartedAtMS: 3000, EndedAtMS: 3100, Files: 1, Path: "seeded/new.go", Created: 1, BytesChanged: 12,
				Restorable: &one}, // the protection summary (T1.4.6): its undo can delete the created file
		},
		NextBeforeSeq: &next,
	}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("first page:\n got %+v\nwant %+v", res, want)
	}

	res, rerr = timelineList(t, s, `{"workspace_id":"`+id+`","limit":2,"before_seq":100003}`)
	if rerr != nil {
		t.Fatalf("timeline.list: %+v", rerr)
	}
	want = proto.TimelineListResult{Actions: []proto.TimelineAction{
		// The token is masked (section 5.6).
		{ActionID: 1001, Kind: "terminal_command", Label: "gh auth login --with-token ghp_…", StartedSeq: 100002, EndedSeq: 100002,
			StartedAtMS: 2000, EndedAtMS: 2500, Files: 1, Path: "seeded/data.csv", Deleted: 1, BytesChanged: 4096,
			Restorable: &zero}, // its undo needs the content of data.csv, which has none stored
	}}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("last page:\n got %+v\nwant %+v", res, want)
	}

	res, rerr = timelineList(t, s, `{"workspace_id":"`+id+`","limit":500,"filter":{"path":"seeded/*.go","kinds":["git_op","terminal_command"],"since_ms":1,"until_ms":9000}}`)
	if rerr != nil || len(res.Actions) != 1 || res.Actions[0].ActionID != 1002 || res.NextBeforeSeq != nil {
		t.Fatalf("filtered: %+v %+v, want action 2 alone", res, rerr)
	}

	// No action: an empty list, not null, and no next page.
	reply := string(s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"timeline.list","params":{"workspace_id":"` + id + `","limit":1,"before_seq":1}}`)))
	if !strings.Contains(reply, `"actions":[]`) || strings.Contains(reply, "next_before_seq") {
		t.Errorf("empty page: %s", reply)
	}
}

// The Timeline stays readable while protection is paused.
func TestTimelineListWhilePaused(t *testing.T) {
	r, id, _ := idle(t)
	seedActions(t, r, id)
	pause(t, r, id)
	res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
	if rerr != nil || len(res.Actions) != 3 {
		t.Fatalf("timeline.list while paused: %+v %+v", res, rerr)
	}
}

func TestTimelineListInvalidParams(t *testing.T) {
	r, id, _ := idle(t)
	for _, tc := range []struct {
		name string
		p    proto.TimelineListParams
	}{
		{"malformed id", proto.TimelineListParams{WorkspaceID: "x", Limit: 1}},
		{"unregistered id", proto.TimelineListParams{WorkspaceID: newID(), Limit: 1}},
		{"limit 0", proto.TimelineListParams{WorkspaceID: id}},
		{"negative limit", proto.TimelineListParams{WorkspaceID: id, Limit: -1}},
		{"limit over 500", proto.TimelineListParams{WorkspaceID: id, Limit: 501}},
		{"unknown kind", proto.TimelineListParams{WorkspaceID: id, Limit: 1, Filter: &proto.TimelineFilter{Kinds: []string{"terminal"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rerr := r.timeline(context.Background(), tc.p)
			if rerr == nil || rerr.Code != proto.CodeInvalidParams {
				t.Errorf("%+v: %+v, want invalid params", tc.p, rerr)
			}
		})
	}
	if _, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 500}); rerr != nil {
		t.Errorf("limit 500: %+v", rerr)
	}
	s := newServer("test", r.log, r)
	if _, rerr := timelineList(t, s, `[]`); rerr == nil || rerr.Code != proto.CodeInvalidParams {
		t.Errorf("params not an object: %+v", rerr)
	}

	if err := os.Remove(filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)); err != nil {
		t.Fatal(err)
	}
	if _, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 1}); rerr == nil || rerr.Code != proto.CodeInvalidParams {
		t.Errorf("database gone: %+v, want invalid params", rerr)
	}
}

// execMeta runs the statements on the database of workspace id.
func execMeta(t *testing.T, r *registry, id string, queries ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// timeline.gaps (P1-FR-42) lists the gaps open or ended at or after
// since_ms, newest start first, and says when the limit cuts them.
func TestTimelineGaps(t *testing.T) {
	r, id, _ := idle(t)
	execMeta(t, r, id, `DELETE FROM gaps`,
		`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (100, 200, 'daemon_stopped'), (300, 400, 'daemon_down')`,
		`INSERT INTO gaps(from_ms, to_ms, scope, reason) VALUES (500, 600, 'dist', 'backpressure')`,
		`INSERT INTO gaps(from_ms, reason) VALUES (700, 'quota_reached')`)
	s := newServer("test", r.log, r)
	call := func(params string) (proto.TimelineGapsResult, *rpcError) {
		t.Helper()
		var resp struct {
			Result proto.TimelineGapsResult `json:"result"`
			Error  *rpcError                `json:"error"`
		}
		reply := s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"timeline.gaps","params":` + params + `}`))
		if err := json.Unmarshal(reply, &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Result, resp.Error
	}

	res, rerr := call(`{"workspace_id":"` + id + `","since_ms":400,"limit":200}`)
	want := proto.TimelineGapsResult{Gaps: []proto.ReportGap{
		{FromMS: 700, Reason: "quota_reached"},
		{FromMS: 500, ToMS: 600, Scope: "dist", Reason: "backpressure"},
		{FromMS: 300, ToMS: 400, Reason: "daemon_down"},
	}}
	if rerr != nil || !reflect.DeepEqual(res, want) {
		t.Errorf("since 400: %+v %+v, want %+v", res, rerr, want)
	}
	res, rerr = call(`{"workspace_id":"` + id + `","since_ms":0,"limit":2}`)
	if rerr != nil || len(res.Gaps) != 2 || res.Gaps[1].FromMS != 500 || !res.More {
		t.Errorf("limit 2: %+v %+v, want the 2 newest and more", res, rerr)
	}
	for _, p := range []string{
		`{"workspace_id":"x","since_ms":0,"limit":1}`,
		`{"workspace_id":"` + id + `","since_ms":0,"limit":0}`,
		`{"workspace_id":"` + id + `","since_ms":0,"limit":201}`,
	} {
		if _, rerr := call(p); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("%s: %+v, want invalid params", p, rerr)
		}
	}
}

// while_not_running (S-19) marks the actions of the start reconcile only:
// never a change an event reported, never a time that another state, a
// pause among them, may explain.
func TestTimelineWhileNotRunning(t *testing.T) {
	r, id, _ := idle(t)
	execMeta(t, r, id, `DELETE FROM gaps`, `DELETE FROM actions`,
		`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (9001, 'a', 100001), (9002, 'b', 100001)`,
		// A stop, the start reconcile; a crash, its reconcile still open.
		`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (1000, 2000, 'daemon_stopped'), (2001, 3000, 'reconcile')`,
		// A later reconcile of the same session.
		`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (4000, 5000, 'reconcile')`,
		// A stop while paused: the first reconcile after it is the resume's.
		`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (6000, 9000, 'paused'), (6500, 7000, 'daemon_stopped'), (9000, 9500, 'reconcile')`,
		// A crash whose start reconcile left no gap before the next stop.
		`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (10000, 11000, 'daemon_down'), (12000, 13000, 'daemon_stopped'), (14000, 14500, 'reconcile')`,
		`INSERT INTO gaps(from_ms, to_ms, reason) VALUES (20000, 21000, 'daemon_down')`,
		`INSERT INTO gaps(from_ms, reason) VALUES (21000, 'reconcile')`,
	)
	// Each action has one version, or two: id, kind, start and no_event.
	n := 0
	action := func(aid, kind, at int, noEvent ...int) {
		t.Helper()
		execMeta(t, r, id, fmt.Sprintf(`INSERT INTO actions(id, kind, started_seq, ended_seq, started_at_ms, ended_at_ms)
			VALUES (%d, %d, %d, %d, %d, %d)`, aid, kind, 100000+aid, 100000+aid, at, at))
		for _, ne := range noEvent {
			n++
			execMeta(t, r, id, fmt.Sprintf(`INSERT INTO versions(path_id, seq, kind, captured_at_ms, action_id, no_event)
				VALUES (%d, %d, 0, %d, %d, %d)`, 9001+n%2, 100000+n, at, aid, ne))
		}
	}
	const burst, restored = 3, 4
	want := map[int64]bool{}
	for _, tc := range []struct {
		aid, kind, at int
		noEvent       []int
		want          bool
	}{
		{1, burst, 1500, []int{1}, false},     // before the start
		{2, burst, 2000, []int{1, 1}, true},   // found by the start reconcile
		{3, burst, 2500, []int{0}, false},     // an event reported it during the reconcile
		{4, burst, 2600, []int{1, 0}, false},  // one of its files has an event
		{5, burst, 3000, []int{1}, true},      // the end of the reconcile
		{6, burst, 4500, []int{1}, false},     // a later reconcile
		{7, burst, 9200, []int{1}, false},     // paused meanwhile
		{8, burst, 11500, []int{1}, false},    // no reconcile gap for this start
		{9, burst, 14200, []int{1}, true},     // the next start's
		{10, restored, 2100, []int{1}, false}, // a restore recovered at the start
		{11, burst, 25000, []int{1}, true},    // the reconcile is still open
		{12, burst, 2700, nil, false},         // no version
	} {
		action(tc.aid, tc.kind, tc.at, tc.noEvent...)
		want[int64(tc.aid)] = tc.want
	}
	res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 100})
	if rerr != nil || len(res.Actions) != len(want) {
		t.Fatalf("timeline.list: %+v %+v", res, rerr)
	}
	for _, a := range res.Actions {
		if a.WhileNotRunning != want[a.ActionID] {
			t.Errorf("action %d at %d: while_not_running %v", a.ActionID, a.StartedAtMS, a.WhileNotRunning)
		}
	}
}
