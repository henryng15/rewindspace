package daemon

// T1.4.7 review of 967d0db: the response line of an inline object.read,
// the temp folder's checks and cap, and the refusals not tested before.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
)

// rawReply serves r on a Unix socket, says hello, sends one request and
// returns its response line as it came off the socket, newline included.
func rawReply(t *testing.T, r *registry, method string, params any) []byte {
	t.Helper()
	dir, err := os.MkdirTemp("", "rwsraw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, SocketName)
	ln, err := listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		newServer("test", r.log, r).serve(ctx, ln)
	}()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		cancel()
		<-done
	})
	conn.SetDeadline(time.Now().Add(captureTimeout))
	rd := bufio.NewReader(conn)
	reply := func(id int, method string, params any) []byte {
		line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
		for {
			got, err := rd.ReadBytes('\n')
			if err != nil {
				t.Fatalf("%s: %v", method, err)
			}
			var msg struct {
				ID *int `json:"id"`
			}
			if err := json.Unmarshal(got, &msg); err == nil && msg.ID != nil && *msg.ID == id {
				return got
			}
		}
	}
	reply(1, proto.MethodHello, proto.HelloParams{Client: "test", ClientVersion: "0", Protocol: proto.ProtocolVersion})
	return reply(2, method, params)
}

// B1: the largest inline read fits the 1 MiB line limit of the extension's
// client and of the architecture (section 5), measured on the socket.
func TestObjectReadInlineFitsLine(t *testing.T) {
	r, id, root := idle(t)
	readable(t, r)
	writeFile(t, filepath.Join(root, "big"), string(randomBytes(3<<20)))
	step(t, r, id)
	bv := latestVersion(t, openDB(t, r, id), "big")
	line := rawReply(t, r, proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: bv, Offset: 0,
		Length: proto.ObjectReadInlineMax})
	var msg struct {
		Result proto.ObjectReadResult `json:"result"`
	}
	if err := json.Unmarshal(line, &msg); err != nil || msg.Result.DataB64 == nil {
		t.Fatalf("object.read of %d bytes: %.200s (%v), want them inline", proto.ObjectReadInlineMax, line, err)
	}
	if len(line) > 1<<20 {
		t.Errorf("the response line of the largest inline read is %d bytes, newline included; want at most %d", len(line), 1<<20)
	}
}

// Nit 5: daemon start does not empty a temp folder that is a symlink.
func TestObjectTempsSymlinkNotFollowed(t *testing.T) {
	target := t.TempDir()
	keep := filepath.Join(target, "keep")
	if err := os.WriteFile(keep, []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "tmp")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	n := newRegistry(filepath.Join(t.TempDir(), "data"), &memKeychain{items: map[string]string{}}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	n.readMounts = func() ([]mounts.Mount, error) { return rootExt4, nil }
	n.procFS = fstest.MapFS{}
	n.tmpDir = link
	n.start(context.Background())
	t.Cleanup(n.stop)
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("a file behind a symlinked temp folder: %v, want it left", err)
	}
}

// Nit 4: at most objectTempMaxFiles temp files and objectTempMaxBytes wait
// in the temp folder; a read beyond either is refused with -32603 and
// writes nothing, and one deleted by the client makes room again.
func TestObjectReadTempCap(t *testing.T) {
	oldFiles, oldBytes := objectTempMaxFiles, objectTempMaxBytes
	t.Cleanup(func() { objectTempMaxFiles, objectTempMaxBytes = oldFiles, oldBytes })
	objectTempMaxFiles, objectTempMaxBytes = 2, 5<<20
	r, id, root := idle(t)
	dir := readable(t, r)
	cl := newIPCClient(t, r)
	writeFile(t, filepath.Join(root, "big"), string(randomBytes(2<<20)))
	step(t, r, id)
	bv := latestVersion(t, openDB(t, r, id), "big")
	read := proto.ObjectReadParams{WorkspaceID: id, VersionID: bv, Offset: 0, Length: 4 << 20}
	var first proto.ObjectReadResult
	cl.must(proto.MethodObjectRead, read, &first)
	cl.must(proto.MethodObjectRead, read, nil)
	cl.fails(proto.CodeInternalError, proto.MethodObjectRead, read) // a third file
	if ents, _ := os.ReadDir(dir); len(ents) != 2 {
		t.Errorf("temp files after a refused read: %d, want 2", len(ents))
	}
	if err := os.Remove(first.TempPath); err != nil {
		t.Fatal(err)
	}
	cl.must(proto.MethodObjectRead, read, nil)

	// The byte cap: 2 files of 2 MiB wait, a third 2 MiB would pass 5 MiB.
	objectTempMaxFiles = 16
	cl.fails(proto.CodeInternalError, proto.MethodObjectRead, read)
	if ents, _ := os.ReadDir(dir); len(ents) != 2 {
		t.Errorf("temp files after a read refused by the byte cap: %d, want 2", len(ents))
	}
}

// Nit 7: a read through a temp file that fails part way, on a chunk whose
// check fails after earlier chunks were written, removes its partial file.
func TestObjectReadTempPartialRemoved(t *testing.T) {
	r, id, root := idle(t)
	dir := readable(t, r)
	cl := newIPCClient(t, r)
	writeFile(t, filepath.Join(root, "big"), string(randomBytes(3<<20)))
	step(t, r, id)
	db := openDB(t, r, id)
	bv := latestVersion(t, db, "big")
	var chunk string
	if err := db.QueryRow(`SELECT lower(hex(c.chunk_id)) FROM chunks c JOIN versions v ON v.object_id = c.object_id
		WHERE v.id = ? ORDER BY c.idx DESC LIMIT 1`, bv).Scan(&chunk); err != nil {
		t.Fatal(err)
	}
	flipRecordByte(t, r, id, db, chunk)
	cl.fails(proto.CodeInvalidParams, proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: bv, Offset: 0, Length: 4 << 20})
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("temp files after a failed read: %v, want none", ents)
	}
}

// Nit 7: a stop of the capture (here a pause) during a read ends it with
// -32603, and the pause does not wait for the read to end.
func TestObjectReadCaptureStopCancels(t *testing.T) {
	r, id, root := idle(t)
	readable(t, r)
	cl := newIPCClient(t, r)
	writeFile(t, filepath.Join(root, "f"), "f")
	step(t, r, id)
	fv := latestVersion(t, openDB(t, r, id), "f")
	c := captureOf(r, id)
	held := make(chan struct{})
	r.mu.Lock()
	r.holdRead = func(ctx context.Context) {
		close(held)
		<-ctx.Done() // the stop cancels the read
	}
	r.mu.Unlock()
	paused := make(chan struct{})
	go func() {
		defer close(paused)
		select {
		case <-held:
		case <-time.After(captureTimeout):
			return
		}
		pause(t, r, id)
	}()
	cl.fails(proto.CodeInternalError, proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: fv, Offset: 0, Length: 10})
	<-paused
	if c.ctx.Err() == nil {
		t.Error("the capture did not stop")
	}
}

// Nit 7: both methods refuse with store_permissions while the store is
// refused (T1.6.1), as timeline.list does.
func TestHistoryReadRefusedStore(t *testing.T) {
	r, id, root := idle(t)
	readable(t, r)
	cl := newIPCClient(t, r)
	writeFile(t, filepath.Join(root, "f"), "f")
	step(t, r, id)
	fv := latestVersion(t, openDB(t, r, id), "f")
	r.mu.Lock()
	r.refuse(errors.New("the store is open to other users"))
	r.mu.Unlock()
	cl.fails(proto.CodeStorePermissions, proto.MethodFileHistory, proto.FileHistoryParams{WorkspaceID: id, Path: "f", Limit: 10})
	cl.fails(proto.CodeStorePermissions, proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: id, VersionID: fv, Offset: 0, Length: 10})
}
