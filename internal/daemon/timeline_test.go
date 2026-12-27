package daemon

// Tests of timeline.list (T1.3.6). The workspaces hold no file, so the
// timeline writer (T1.3.7) adds no action of its own.

import (
	"context"
	"database/sql"
	"encoding/json"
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
