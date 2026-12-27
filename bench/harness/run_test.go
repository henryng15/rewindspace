package main

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

// The client skips the notifications the daemon sends between replies
// and reports an error reply.
func TestRPCSkipsNotifications(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		r := bufio.NewReader(server)
		r.ReadString('\n')
		server.Write([]byte(`{"jsonrpc":"2.0","method":"status.changed","params":{"workspace_id":"x"}}` + "\n" +
			`{"jsonrpc":"2.0","id":1,"result":{"workspace_id":"abc"}}` + "\n"))
		r.ReadString('\n')
		server.Write([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"bad"}}` + "\n"))
	}()
	cl := &rpcClient{conn: client, r: bufio.NewReader(client)}
	var res struct {
		WorkspaceID string `json:"workspace_id"`
	}
	if err := cl.call("workspace.register", map[string]string{"root": "/x"}, &res); err != nil || res.WorkspaceID != "abc" {
		t.Fatalf("call = %+v, %v; want workspace abc", res, err)
	}
	if err := cl.call("workspace.status", nil, nil); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Errorf("error reply gave %v", err)
	}
}

// waitNote finds a notification kept while a call waited for its reply,
// then one read after it, and skips those that do not match.
func TestRPCWaitNote(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		r := bufio.NewReader(server)
		r.ReadString('\n')
		server.Write([]byte(`{"jsonrpc":"2.0","method":"restore.progress","params":{"restore_id":1,"state":"committed"}}` + "\n" +
			`{"jsonrpc":"2.0","method":"status.changed","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n" +
			`{"jsonrpc":"2.0","method":"restore.progress","params":{"restore_id":2,"state":"applying"}}` + "\n" +
			`{"jsonrpc":"2.0","method":"restore.progress","params":{"restore_id":2,"state":"committed"}}` + "\n"))
		time.Sleep(time.Second)
	}()
	cl := &rpcClient{conn: client, r: bufio.NewReader(client), keep: map[string]bool{"restore.progress": true}}
	if err := cl.call("restore.apply", nil, nil); err != nil {
		t.Fatal(err)
	}
	state := func(id int, want string) func(json.RawMessage) bool {
		return func(b json.RawMessage) bool {
			var p struct {
				RestoreID int    `json:"restore_id"`
				State     string `json:"state"`
			}
			return json.Unmarshal(b, &p) == nil && p.RestoreID == id && p.State == want
		}
	}
	if err := cl.waitNote("restore.progress", time.Second, state(1, "committed")); err != nil {
		t.Fatalf("kept note: %v", err)
	}
	if err := cl.waitNote("restore.progress", time.Second, state(2, "committed")); err != nil {
		t.Fatalf("note read after the reply: %v", err)
	}
	if err := cl.waitNote("restore.progress", 100*time.Millisecond, state(3, "committed")); err == nil {
		t.Error("a note that never comes: no error")
	}
}
