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
	"slices"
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

// notifyTimeout bounds the write of a notification: a client that does
// not read it loses its connection.
const notifyTimeout = time.Second

// notifyQueue is how many notifications wait for one client before its
// connection is closed.
const notifyQueue = 256

// client is one connection. mu orders the writes of replies and
// notifications; greeted, under server.mu, says daemon.hello succeeded.
// Notifications wait in notes for the connection's writer, so their
// sender, which holds the registry's lock, never waits for a client.
type client struct {
	mu      sync.Mutex
	c       net.Conn
	greeted bool
	notes   chan []byte
	done    chan struct{} // closed when the connection ends
}

func newClient(c net.Conn) *client {
	return &client{c: c, notes: make(chan []byte, notifyQueue), done: make(chan struct{})}
}

// writeNotes writes the queued notifications until the connection ends.
func (s *server) writeNotes(cl *client) {
	defer s.wg.Done()
	for {
		select {
		case <-cl.done:
			return
		case line := <-cl.notes:
			if err := cl.write(line, notifyTimeout); err != nil {
				s.log.Debug("notification not sent, closing the connection", "err", err)
				cl.c.Close()
				return
			}
		}
	}
}

// write sends line, waiting at most timeout for it when that is not 0.
func (cl *client) write(line []byte, timeout time.Duration) error {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	if err := cl.c.SetWriteDeadline(deadline); err != nil {
		return err
	}
	_, err := cl.c.Write(append(slices.Clip(line), '\n'))
	return err
}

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
	conns map[net.Conn]*client
	wg    sync.WaitGroup // one per connection goroutine
}

func newServer(version string, log *slog.Logger, reg *registry) *server {
	s := &server{
		version:     version,
		started:     time.Now(),
		log:         log,
		reg:         reg,
		shutdownReq: make(chan string, 1),
		conns:       make(map[net.Conn]*client),
	}
	if reg != nil {
		notify := s.notifyStatus
		reg.notify.Store(&notify)
		risky := s.notifyRisky
		reg.notifyRisky.Store(&risky)
		notifyRestore := s.notifyRestore
		reg.notifyRestore.Store(&notifyRestore)
		notifyGC := s.notifyGC
		reg.notifyGC.Store(&notifyGC)
	}
	return s
}

// notifyStatus sends status.changed to every client that said hello.
func (s *server) notifyStatus(p proto.StatusChangedParams) {
	s.broadcast(proto.NotifyStatusChanged, p)
}

// notifyRisky sends action.risky to every client that said hello.
func (s *server) notifyRisky(p proto.ActionRiskyParams) {
	s.broadcast(proto.NotifyActionRisky, p)
}

// notifyRestore sends restore.progress to every client that said hello.
func (s *server) notifyRestore(p proto.RestoreProgressParams) {
	s.broadcast(proto.NotifyRestoreProgress, p)
}

// notifyGC sends storage.gc.finished to every client that said hello.
func (s *server) notifyGC(p proto.StorageGCFinishedParams) {
	s.broadcast(proto.NotifyStorageGCFinished, p)
}

// broadcast sends the notification method with params to every client
// that said hello.
func (s *server) broadcast(method string, params any) {
	// The params are plain structs; encoding them cannot fail.
	line, _ := json.Marshal(notification{JSONRPC: "2.0", Method: method, Params: params})
	s.mu.Lock()
	var to []*client
	for _, cl := range s.conns {
		if cl.greeted {
			to = append(to, cl)
		}
	}
	s.mu.Unlock()
	for _, cl := range to {
		select {
		case cl.notes <- line:
		default:
			s.log.Debug("client does not read notifications, closing the connection")
			cl.c.Close()
		}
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
		s.conns[c] = newClient(c)
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serveConn(c)
	}
}

func (s *server) serveConn(c net.Conn) {
	s.mu.Lock()
	cl := s.conns[c]
	if cl == nil { // a connection served without acceptLoop, in tests
		cl = newClient(c)
		s.conns[c] = cl
	}
	s.mu.Unlock()
	defer s.wg.Done()
	defer close(cl.done)
	s.wg.Add(1)
	go s.writeNotes(cl)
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
		reply, hello := s.respond(line)
		if reply != nil {
			if err := cl.write(reply, 0); err != nil {
				s.log.Debug("write failed", "err", err)
				return
			}
		}
		if hello { // after the reply, so no notification comes before it
			s.mu.Lock()
			cl.greeted = true
			s.mu.Unlock()
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		s.log.Warn("request line too long, closing connection", "max_bytes", maxLineBytes)
		reply := errorReply(nil, proto.CodeInvalidRequest,
			fmt.Sprintf("Invalid Request: line longer than %d bytes", maxLineBytes), nil)
		cl.write(reply, 0)
	}
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // nil when absent: a notification
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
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
	reply, _ := s.respond(line)
	return reply
}

// respond handles one request line: it returns the reply, nil for a
// notification, and whether it was a daemon.hello that succeeded.
func (s *server) respond(line []byte) (reply []byte, hello bool) {
	if !json.Valid(line) {
		return errorReply(nil, proto.CodeParseError, "Parse error", nil), false
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		// Valid JSON of the wrong shape: a batch, a scalar, a field of the
		// wrong type.
		return errorReply(nil, proto.CodeInvalidRequest, "Invalid Request", nil), false
	}
	if !validID(req.ID) {
		return errorReply(nil, proto.CodeInvalidRequest, "Invalid Request: id must be a string, a number or null", nil), false
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		return errorReply(req.ID, proto.CodeInvalidRequest, `Invalid Request: need "jsonrpc":"2.0" and a method`, nil), false
	}

	result, rerr := s.dispatch(req.Method, req.Params)
	hello = req.Method == proto.MethodHello && rerr == nil
	if req.ID == nil {
		return nil, hello
	}
	if rerr != nil {
		b, _ := json.Marshal(response{JSONRPC: "2.0", ID: req.ID, Error: rerr})
		return b, false
	}
	// The result types are plain structs; encoding them cannot fail.
	b, _ := json.Marshal(response{JSONRPC: "2.0", ID: req.ID, Result: result})
	return b, hello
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

	case proto.MethodWorkspaceUnregister:
		var p proto.WorkspaceUnregisterParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.unregister(context.Background(), p)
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

	case proto.MethodCheckpointBarrier:
		var p proto.CheckpointBarrierParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.barrier(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodWorkspacePause:
		var p proto.WorkspacePauseParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.pause(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodWorkspaceResume:
		var p proto.WorkspaceResumeParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.resume(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodHistoryPurgePrepare:
		var p proto.HistoryPurgePrepareParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.purgePrepare(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodHistoryPurge:
		var p proto.HistoryPurgeParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.purge(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodWorkspaceReport:
		var p proto.WorkspaceReportParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.report(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodStorageUsage:
		var p proto.StorageUsageParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.storageUsage(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodStorageGC:
		var p proto.StorageGCParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.storageGC(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodWorkspaceStatus:
		var p proto.WorkspaceStatusParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.status(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodTimelineList:
		var p proto.TimelineListParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.timeline(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodTimelineGaps:
		var p proto.TimelineGapsParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.timelineGaps(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodRestorePlan:
		var p proto.RestorePlanParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.restorePlan(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodRestoreApply:
		var p proto.RestoreApplyParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.restoreApply(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodRestoreUndo:
		var p proto.RestoreUndoParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.restoreUndo(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodRestoreList:
		var p proto.RestoreListParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.restoreList(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		res.DaemonStartedAtMS = s.started.UnixMilli()
		return res, nil

	case proto.MethodActionGet:
		var p proto.ActionGetParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.actionGet(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodCheckpointCreate:
		var p proto.CheckpointCreateParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.checkpointCreate(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodFileHistory:
		var p proto.FileHistoryParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.fileHistory(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodObjectRead:
		var p proto.ObjectReadParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.objectRead(context.Background(), p)
		if rerr != nil {
			return nil, rerr
		}
		return res, nil

	case proto.MethodEventsIngest:
		var p proto.EventsIngestParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		res, rerr := s.reg.ingestEvents(context.Background(), p)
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
