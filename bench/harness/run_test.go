package main

import (
	"bufio"
	"net"
	"strings"
	"testing"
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
