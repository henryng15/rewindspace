//go:build darwin

package main

/*
#cgo LDFLAGS: -framework CoreServices -framework CoreFoundation
#include <stdlib.h>
#include "fsevents_darwin.h"
*/
import "C"

import (
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

var (
	streams sync.Map // uintptr -> *Stream
	handles atomic.Uint64
)

//export s7event
func s7event(h C.uintptr_t, path *C.char, flags C.uint32_t, id, inode C.uint64_t) {
	if s, ok := streams.Load(uintptr(h)); ok {
		s.(*Stream).add(C.GoString(path), uint32(flags), uint64(id), uint64(inode))
	}
}

//export s7batch
func s7batch(h C.uintptr_t) {
	if s, ok := streams.Load(uintptr(h)); ok {
		s.(*Stream).endBatch()
	}
}

// Open starts a stream on root and delivers its events on a serial queue.
func Open(root string, o Options) *Stream {
	h := uintptr(handles.Add(1))
	s := newStream(h)
	streams.Store(h, s)
	since := o.Since
	if since == 0 {
		since = sinceNow
	}
	flags := o.Flags
	if flags == 0 {
		flags = defaultFlags
	}
	open := func(roots []string, share *C.struct_s7stream) *C.struct_s7stream {
		croots := C.CString(strings.Join(roots, "\n"))
		defer C.free(unsafe.Pointer(croots))
		c := C.s7open(croots, C.uint64_t(since), C.double(o.Latency), C.uint32_t(flags), C.uintptr_t(h), share)
		if c == nil {
			panic("FSEventStreamCreate or Start failed for " + strings.Join(roots, " "))
		}
		return c
	}
	first := open(append([]string{root}, o.Also...), nil)
	s.c = unsafe.Pointer(first)
	if o.Second != "" {
		s.c2 = unsafe.Pointer(open([]string{o.Second}, first))
	}
	return s
}

func (s *Stream) ref() *C.struct_s7stream { return (*C.struct_s7stream)(s.c) }

// Flush is FSEventStreamFlushSync.
func (s *Stream) Flush() {
	C.s7flush(s.ref())
	if s.c2 != nil {
		C.s7flush((*C.struct_s7stream)(s.c2))
	}
}

// Latest is FSEventStreamGetLatestEventId.
func (s *Stream) Latest() uint64 { return uint64(C.s7latest(s.ref())) }

// Close stops and releases the stream.
func (s *Stream) Close() {
	if s.c2 != nil {
		C.s7close((*C.struct_s7stream)(s.c2))
	}
	C.s7close(s.ref())
	streams.Delete(s.h)
}

func currentEventID() uint64 { return uint64(C.s7current()) }

func deviceUUID(path string) string {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var buf [64]C.char
	if C.s7uuid(cpath, &buf[0], C.size_t(len(buf))) == 0 {
		return ""
	}
	return C.GoString(&buf[0])
}
