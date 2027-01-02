//go:build darwin && cgo

#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <stdlib.h>
#include "fsevents_darwin.h"
#include "_cgo_export.h"

struct rws_stream {
	FSEventStreamRef ref;
	dispatch_queue_t queue;
};

// rws_utf8 returns s as a malloc'd UTF-8 string, or NULL. It does not use the
// file system representation, so the text is the one FSEvents reports.
static char *rws_utf8(CFStringRef s) {
	if (s == NULL) {
		return NULL;
	}
	CFIndex size = CFStringGetMaximumSizeForEncoding(CFStringGetLength(s), kCFStringEncodingUTF8) + 1;
	char *buf = malloc((size_t)size);
	if (buf != NULL && !CFStringGetCString(s, buf, size, kCFStringEncodingUTF8)) {
		free(buf);
		return NULL;
	}
	return buf;
}

// rws_callback only copies the events of one delivery to Go. With UseCFTypes
// and UseExtendedData, paths is an array of dictionaries.
static void rws_callback(ConstFSEventStreamRef ref, void *info, size_t n, void *paths,
		const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	for (size_t i = 0; i < n; i++) {
		CFDictionaryRef d = CFArrayGetValueAtIndex((CFArrayRef)paths, (CFIndex)i);
		CFNumberRef number = CFDictionaryGetValue(d, kFSEventStreamEventExtendedFileIDKey);
		int64_t inode = 0;
		if (number != NULL && !CFNumberGetValue(number, kCFNumberSInt64Type, &inode)) {
			inode = 0;
		}
		char *path = rws_utf8(CFDictionaryGetValue(d, kFSEventStreamEventExtendedDataPathKey));
		rwsEvent((uintptr_t)info, path, flags[i], ids[i], (uint64_t)inode);
		free(path);
	}
}

struct rws_stream *rws_open(char **paths, int n, double latency, uintptr_t h) {
	CFMutableArrayRef roots = CFArrayCreateMutable(NULL, n, &kCFTypeArrayCallBacks);
	for (int i = 0; i < n; i++) {
		CFStringRef p = CFStringCreateWithCString(NULL, paths[i], kCFStringEncodingUTF8);
		if (p == NULL) {
			CFRelease(roots);
			return NULL;
		}
		CFArrayAppendValue(roots, p);
		CFRelease(p);
	}
	FSEventStreamContext ctx = {0, (void *)h, NULL, NULL, NULL};
	FSEventStreamCreateFlags create = kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer |
		kFSEventStreamCreateFlagWatchRoot | kFSEventStreamCreateFlagUseCFTypes |
		kFSEventStreamCreateFlagUseExtendedData;
	FSEventStreamRef ref = FSEventStreamCreate(NULL, rws_callback, &ctx, roots,
		kFSEventStreamEventIdSinceNow, latency, create);
	CFRelease(roots);
	if (ref == NULL) {
		return NULL;
	}
	struct rws_stream *s = malloc(sizeof *s);
	if (s == NULL) {
		FSEventStreamRelease(ref);
		return NULL;
	}
	s->ref = ref;
	s->queue = dispatch_queue_create("rewindspace.fsevents", DISPATCH_QUEUE_SERIAL);
	FSEventStreamSetDispatchQueue(ref, s->queue);
	if (!FSEventStreamStart(ref)) {
		FSEventStreamInvalidate(ref);
		FSEventStreamRelease(ref);
		dispatch_release(s->queue);
		free(s);
		return NULL;
	}
	return s;
}

static void rws_noop(void *unused) {}

void rws_close(struct rws_stream *s) {
	FSEventStreamStop(s->ref);
	FSEventStreamInvalidate(s->ref);
	// The queue is serial: this waits for a callback that is still running.
	dispatch_sync_f(s->queue, NULL, rws_noop);
	FSEventStreamRelease(s->ref);
	dispatch_release(s->queue);
	free(s);
}
