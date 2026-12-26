package main

// In-process tests of runStatus against fake daemons that misbehave. The
// real daemon is covered by the integration tests in main_test.go.

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// fakeDaemon listens on the socket rws resolves from a temp
// XDG_RUNTIME_DIR. It reads the first request line and hands the
// connection to answer.
func fakeDaemon(t *testing.T, answer func(c net.Conn)) {
	t.Helper()
	root, err := os.MkdirTemp("", "rws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	run := filepath.Join(root, "run")
	if err := os.MkdirAll(filepath.Join(run, "rewindspace"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", run)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	ln, err := net.Listen("unix", filepath.Join(run, "rewindspace", "daemon.sock"))
	if err != nil {
		t.Fatal(err)
	}
	conns := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		conns <- c
		bufio.NewReader(c).ReadString('\n')
		answer(c)
	}()
	t.Cleanup(func() {
		ln.Close()
		select {
		case c := <-conns:
			c.Close()
		default:
		}
	})
}

func TestStatusMisbehavingDaemon(t *testing.T) {
	old := rpcTimeout
	rpcTimeout = 300 * time.Millisecond
	t.Cleanup(func() { rpcTimeout = old })

	cases := []struct {
		name   string
		answer func(c net.Conn)
		want   string
	}{
		{"hangs", func(net.Conn) {}, "rws: the daemon did not answer within 300ms\n"},
		{"closes", func(c net.Conn) { c.Close() }, "rws: the daemon closed the connection\n"},
		{"wrong id", func(c net.Conn) {
			fmt.Fprintln(c, `{"jsonrpc":"2.0","id":7,"result":{}}`)
		}, "rws: reply for request 7, want 1\n"},
		{"not JSON", func(c net.Conn) {
			fmt.Fprintln(c, `not json`)
		}, "rws: unreadable reply from the daemon: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeDaemon(t, tc.answer)
			// runStatus runs on its own goroutine, so a hang fails the test
			// after 3 s instead of blocking it (issue #17).
			var stdout, stderr strings.Builder
			done := make(chan int, 1)
			go func() { done <- runStatus(&stdout, &stderr) }()
			var code int
			select {
			case code = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("runStatus did not return within 3 s; the exchange must be bounded by rpcTimeout")
			}
			if code != 1 || stdout.String() != "" || !strings.HasPrefix(stderr.String(), tc.want) {
				t.Errorf("runStatus = %d, stdout %q, stderr %q; want 1, nothing, %q", code, stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}

// T1.6.3: after daemon.hello the daemon also sends notifications, such as
// status.changed; a call skips them and takes the reply with its id.
func TestCallSkipsNotifications(t *testing.T) {
	note := `{"jsonrpc":"2.0","method":"status.changed","params":{"workspace_id":"3f2a9c4e1b7d40e8a6c5f0d9e2b1a374","state":"protected"}}`
	fakeDaemon(t, func(c net.Conn) {
		fmt.Fprintln(c, note)
		fmt.Fprintf(c, `{"jsonrpc":"2.0","id":1,"result":{"daemon_version":"x","protocol":%d,"capabilities":[]}}`+"\n", proto.ProtocolVersion)
		bufio.NewReader(c).ReadString('\n')
		fmt.Fprintln(c, note)
		fmt.Fprintln(c, `{"jsonrpc":"2.0","id":2,"result":{"daemon_version":"x","protocol":1,"uptime_ms":1000,"pid":42}}`)
	})
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	go func() { done <- runStatus(&stdout, &stderr) }()
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(stdout.String(), "pid:            42") {
			t.Errorf("runStatus = %d, stdout %q, stderr %q; want 0 and pid 42", code, stdout.String(), stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runStatus did not return within 3 s")
	}
}
