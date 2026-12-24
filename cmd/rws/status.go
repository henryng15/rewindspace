package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/henryng15/rewindspace/internal/daemon"
	"github.com/henryng15/rewindspace/internal/proto"
)

// rpcTimeout bounds the whole exchange with the daemon. A var so tests can
// shorten it.
var rpcTimeout = 5 * time.Second

// runStatus prints the running daemon's version, protocol, uptime and pid
// (P0-FR-08). It returns 1 when no daemon answers.
func runStatus(stdout, stderr io.Writer) int {
	paths, err := daemon.DefaultPaths(os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "rws:", err)
		return 1
	}
	sock := filepath.Join(paths.StateDir, daemon.SocketName)
	conn, err := net.DialTimeout("unix", sock, rpcTimeout)
	if err != nil {
		// No socket file, or a stale one that a killed daemon left behind.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			fmt.Fprintf(stderr, "rws: the daemon is not running (nothing listens on %s)\n", sock)
		} else {
			fmt.Fprintf(stderr, "rws: cannot connect to the daemon at %s: %v\n", sock, err)
		}
		return 1
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(rpcTimeout))
	c := &client{conn: conn, r: bufio.NewReader(conn)}

	var h proto.HelloResult
	var s proto.StatusResult
	err = c.call(proto.MethodHello, proto.HelloParams{Client: "rws", ClientVersion: version, Protocol: proto.ProtocolVersion}, &h)
	if err == nil {
		err = c.call(proto.MethodStatus, nil, &s)
	}
	if err != nil {
		fmt.Fprintln(stderr, "rws:", describe(err))
		return 1
	}
	uptime := (time.Duration(s.UptimeMS) * time.Millisecond).Truncate(time.Second)
	fmt.Fprintf(stdout, "daemon_version: %s\nprotocol:       %d\nuptime:         %s\npid:            %d\n",
		s.DaemonVersion, s.Protocol, uptime, s.PID)
	return 0
}

// describe turns an error from the exchange into a message for the user.
func describe(err error) string {
	var rerr *rpcError
	var mismatch proto.ProtocolMismatchData
	switch {
	case errors.As(err, &rerr) && rerr.Code == proto.CodeProtocolMismatch && json.Unmarshal(rerr.Data, &mismatch) == nil:
		return fmt.Sprintf("protocol mismatch: the daemon speaks protocol %d, rws speaks protocol %d; use rws and rewindspaced from the same release",
			mismatch.DaemonProtocol, mismatch.ClientProtocol)
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Sprintf("the daemon did not answer within %s", rpcTimeout)
	case errors.Is(err, io.EOF), errors.Is(err, syscall.ECONNRESET):
		return "the daemon closed the connection"
	}
	return err.Error()
}

// client is a minimal JSON-RPC 2.0 client: one request at a time on one
// connection.
type client struct {
	conn net.Conn
	r    *bufio.Reader
	id   int
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("daemon error %d: %s", e.Code, e.Message) }

// call sends one request and decodes the result into result.
func (c *client) call(method string, params, result any) error {
	c.id++
	req := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", c.id, method, params}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := c.conn.Write(append(b, '\n')); err != nil {
		return err
	}
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return err
	}
	var resp struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("unreadable reply from the daemon: %w", err)
	}
	if string(resp.ID) != strconv.Itoa(c.id) {
		return fmt.Errorf("reply for request %s, want %d", resp.ID, c.id)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if err := json.Unmarshal(resp.Result, result); err != nil {
		return fmt.Errorf("unreadable %s result: %w", method, err)
	}
	return nil
}
