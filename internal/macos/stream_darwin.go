//go:build darwin && cgo

package macos

/*
#cgo LDFLAGS: -framework CoreServices -framework CoreFoundation
#include <CoreServices/CoreServices.h>
#include <stdlib.h>
#include "fsevents_darwin.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime/cgo"
	"sync"
	"time"
	"unsafe"
)

// The build fails if a flag of record.go differs from CoreServices.
func _() {
	var equal [1]struct{}
	_ = equal[uint32(C.kFSEventStreamEventFlagMustScanSubDirs)-MustScanSubDirs]
	_ = equal[uint32(C.kFSEventStreamEventFlagUserDropped)-UserDropped]
	_ = equal[uint32(C.kFSEventStreamEventFlagKernelDropped)-KernelDropped]
	_ = equal[uint32(C.kFSEventStreamEventFlagEventIdsWrapped)-EventIDsWrapped]
	_ = equal[uint32(C.kFSEventStreamEventFlagRootChanged)-RootChanged]
	_ = equal[uint32(C.kFSEventStreamEventFlagMount)-Mount]
	_ = equal[uint32(C.kFSEventStreamEventFlagUnmount)-Unmount]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemCreated)-ItemCreated]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemRemoved)-ItemRemoved]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemInodeMetaMod)-ItemInodeMetaMod]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemRenamed)-ItemRenamed]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemModified)-ItemModified]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemFinderInfoMod)-ItemFinderInfoMod]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemChangeOwner)-ItemChangeOwner]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemXattrMod)-ItemXattrMod]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemIsFile)-ItemIsFile]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemIsDir)-ItemIsDir]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemIsSymlink)-ItemIsSymlink]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemIsHardlink)-ItemIsHardlink]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemIsLastHardlink)-ItemIsLastHardlink]
	_ = equal[uint32(C.kFSEventStreamEventFlagItemCloned)-ItemCloned]
}

// Stream is one FSEvents stream over one or more paths.
type Stream struct {
	queue  *queue
	handle cgo.Handle // names queue for the callback
	c      *C.struct_rws_stream
	close  sync.Once
}

// Open starts one stream over paths, which reports what happens from now on.
// One stream keeps the order of the events across its paths; two streams do
// not (spike S7). latency is the time FSEvents may wait to group events, and
// queueLen the number of records held for Read before they are dropped.
func Open(paths []string, latency time.Duration, queueLen int) (*Stream, error) {
	if len(paths) == 0 || queueLen < 1 {
		return nil, errors.New("macos: Open needs a path and a queue of at least one record")
	}
	cpaths := make([]*C.char, len(paths))
	for i, p := range paths {
		cpaths[i] = C.CString(p)
		defer C.free(unsafe.Pointer(cpaths[i]))
	}
	s := &Stream{queue: newQueue(queueLen)}
	s.handle = cgo.NewHandle(s.queue)
	s.c = C.rws_open(&cpaths[0], C.int(len(cpaths)), C.double(latency.Seconds()), C.uintptr_t(s.handle))
	if s.c == nil {
		s.handle.Delete()
		return nil, fmt.Errorf("macos: cannot start an FSEvents stream on %q", paths)
	}
	return s, nil
}

//export rwsEvent
func rwsEvent(h C.uintptr_t, path *C.char, flags C.uint32_t, id, inode C.uint64_t) {
	r := Record{Flags: uint32(flags), ID: uint64(id), Inode: uint64(inode)}
	if path == nil {
		// The event cannot be named, so it counts as lost.
		r.Flags |= MustScanSubDirs | UserDropped
	} else {
		r.Path = C.GoString(path)
	}
	cgo.Handle(h).Value().(*queue).put(r)
}

// Read blocks until there are records and returns all that are queued, in
// delivery order. If the queue was full, the last record is a lost one (empty
// Path). After Close it returns what is still queued, then ErrClosed.
func (s *Stream) Read() ([]Record, error) { return s.queue.read() }

// Close stops the stream and unblocks Read. It is safe to call more than once
// and at the same time as Read. The error is always nil.
func (s *Stream) Close() error {
	s.close.Do(func() {
		C.rws_close(s.c)
		// No callback runs any more, so none can look the handle up.
		s.handle.Delete()
		s.queue.close()
	})
	return nil
}
