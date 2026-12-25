package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

const (
	// maxLineBytes bounds one request line, newline not counted. Phase 0
	// requests are tiny; a longer line gets CodeInvalidRequest and the
	// connection is closed.
	maxLineBytes = 1 << 20
)

// shutdownGrace is how long in-flight requests may run after a shutdown
// before their connections are closed. A var so tests can shorten it.
var shutdownGrace = 5 * time.Second

// server answers JSON-RPC 2.0 requests, one goroutine per connection, each
// connection's requests in order.
type server struct {
	version string
	started time.Time
	log     *slog.Logger
	reg     *registry

	// shutdownReq receives the reason of the first daemon.shutdown.
	shutdownReq chan string

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup // one per connection goroutine
}

func newServer(version string, log *slog.Logger, reg *registry) *server {
	return &server{
		version:     version,
		started:     time.Now(),
		log:         log,
		reg:         reg,
		shutdownReq: make(chan string, 1),
		conns:       make(map[net.Conn]struct{}),
	}
}

// serve accepts connections until ctx is done or a client asks for a
// shutdown, then stops: no new connections, the socket file removed, idle
// connections closed, in-flight requests answered within shutdownGrace.
// It returns the shutdown reason.
func (s *server) serve(ctx context.Context, ln *net.UnixListener) string {
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		s.acceptLoop(ln)
	}()

	var reason string
	select {
	case <-ctx.Done():
		reason = "signal"
	case reason = <-s.shutdownReq:
	}

	ln.Close()   // also unlinks the socket file
	<-acceptDone // no new connections from here on
	s.mu.Lock()
	for c := range s.conns {
		// Unblocks a connection waiting for its next request. A request
		// being handled still gets its reply.
		c.SetReadDeadline(time.Now())
	}
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
		s.log.Warn("closing connections still busy after the shutdown grace period")
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		<-done
	}
	return reason
}

func (s *server) acceptLoop(ln *net.UnixListener) {
	var backoff time.Duration
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// For example EMFILE: wait and retry rather than stop serving.
			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			s.log.Warn("accept failed", "err", err, "retry_in", backoff)
			time.Sleep(backoff)
			continue
		}
		backoff = 0
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serveConn(c)
	}
}

func (s *server) serveConn(c net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.Close()
	}()

	sc := bufio.NewScanner(c)
	// The buffer holds the line and its newline.
	sc.Buffer(make([]byte, 0, 4096), maxLineBytes+1)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		reply := s.handle(line)
		if reply == nil {
			continue
		}
		if _, err := c.Write(append(reply, '\n')); err != nil {
			s.log.Debug("write failed", "err", err)
			return
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		s.log.Warn("request line too long, closing connection", "max_bytes", maxLineBytes)
		reply := errorReply(nil, proto.CodeInvalidRequest,
			fmt.Sprintf("Invalid Request: line longer than %d bytes", maxLineBytes), nil)
		c.Write(append(reply, '\n'))
	}
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // nil when absent: a notification
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // nil encodes as null
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func errorReply(id json.RawMessage, code int, msg string, data any) []byte {
	b, _ := json.Marshal(response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg, Data: data}})
	return b
}

// handle answers one request line. It returns nil for a notification.
func (s *server) handle(line []byte) []byte {
	if !json.Valid(line) {
		return errorReply(nil, proto.CodeParseError, "Parse error", nil)
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		// Valid JSON of the wrong shape: a batch, a scalar, a field of the
		// wrong type.
		return errorReply(nil, proto.CodeInvalidRequest, "Invalid Request", nil)
	}
	if !validID(req.ID) {
		return errorReply(nil, proto.CodeInvalidRequest, "Invalid Request: id must be a string, a number or null", nil)
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		return errorReply(req.ID, proto.CodeInvalidRequest, `Invalid Request: need "jsonrpc":"2.0" and a method`, nil)
	}

	result, rerr := s.dispatch(req.Method, req.Params)
	if req.ID == nil {
		return nil
	}
	if rerr != nil {
		b, _ := json.Marshal(response{JSONRPC: "2.0", ID: req.ID, Error: rerr})
		return b
	}
	// The result types are plain structs; encoding them cannot fail.
	b, _ := json.Marshal(response{JSONRPC: "2.0", ID: req.ID, Result: result})
	return b
}

// validID accepts an absent id and the JSON-RPC id types.
func validID(id json.RawMessage) bool {
	return len(id) == 0 || (id[0] != '{' && id[0] != '[' && id[0] != 't' && id[0] != 'f')
}

func (s *server) dispatch(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case proto.MethodHello:
		var p proto.HelloParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if p.Protocol <= 0 {
			return nil, invalidParams(errors.New("protocol must be a positive integer"))
		}
		if p.Protocol != proto.ProtocolVersion {
			s.log.Warn("protocol mismatch", "client", p.Client, "client_protocol", p.Protocol)
			return nil, &rpcError{
				Code:    proto.CodeProtocolMismatch,
				Message: "protocol_mismatch",
				Data:    proto.ProtocolMismatchData{DaemonProtocol: proto.ProtocolVersion, ClientProtocol: p.Protocol},
			}
		}
		s.log.Info("hello", "client", p.Client, "client_version", p.ClientVersion)
		return proto.HelloResult{DaemonVersion: s.version, Protocol: proto.ProtocolVersion, Capabilities: []string{}}, nil

	case proto.MethodStatus:
		var p proto.StatusParams
		if err := decodeOptionalParams(params, &p); err != nil {
			return nil, err
		}
		return proto.StatusResult{
			DaemonVersion: s.version,
			Protocol:      proto.ProtocolVersion,
			UptimeMS:      time.Since(s.started).Milliseconds(),
			PID:           os.Getpid(),
		}, nil

	case proto.MethodShutdown:
		var p proto.ShutdownParams
		if err := decodeOptionalParams(params, &p); err != nil {
			return nil, err
		}
		// The reply is written before the connection's next read, and
		// serve waits for that before it stops: reply first, then exit.
		reason := p.Reason
		if reason == "" {
			reason = "rpc"
		}
		select {
		case s.shutdownReq <- reason:
		default: // a shutdown is already on its way
		}
		return proto.ShutdownResult{}, nil

	case proto.MethodWorkspaceProbe:
		var p proto.WorkspaceProbeParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.probe(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodWorkspaceRegister:
		var p proto.WorkspaceRegisterParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.register(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodSettingsSet:
		var p proto.SettingsSetParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.setSetting(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil
	}
	return nil, &rpcError{Code: proto.CodeMethodNotFound, Message: "Method not found"}
}

// decodeParams decodes a required params object. Unknown fields are
// accepted so a newer client of the same major protocol still works.
func decodeParams(raw json.RawMessage, v any) *rpcError {
	if len(raw) == 0 || raw[0] != '{' {
		return invalidParams(errors.New("params must be an object"))
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return invalidParams(err)
	}
	return nil
}

// decodeOptionalParams also accepts absent or null params.
func decodeOptionalParams(raw json.RawMessage, v any) *rpcError {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return decodeParams(raw, v)
}

func invalidParams(err error) *rpcError {
	return &rpcError{Code: proto.CodeInvalidParams, Message: "Invalid params: " + err.Error()}
}
