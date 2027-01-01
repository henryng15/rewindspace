//go:build darwin

#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <stdlib.h>
#include <sys/stat.h>
#include "fsevents_darwin.h"
#include "_cgo_export.h"

struct s7stream {
	FSEventStreamRef ref;
	dispatch_queue_t queue;
	uint32_t flags;
};

// s7callback hands every event of one delivery to Go. Paths are converted as
// plain UTF-8, not as file system representation, so the text is the one
// FSEvents reports.
static void s7callback(ConstFSEventStreamRef ref, void *info, size_t n, void *paths,
		const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	uintptr_t h = (uintptr_t)info;
	int cf = 0;
	// The low bit of the handle says whether the stream uses CF types.
	cf = (int)(h & 1);
	h >>= 1;
	for (size_t i = 0; i < n; i++) {
		char buf[4096];
		uint64_t inode = 0;
		char *path = buf;
		if (cf) {
			CFDictionaryRef d = CFArrayGetValueAtIndex((CFArrayRef)paths, (CFIndex)i);
			CFStringRef p = CFDictionaryGetValue(d, kFSEventStreamEventExtendedDataPathKey);
			CFNumberRef ino = CFDictionaryGetValue(d, kFSEventStreamEventExtendedFileIDKey);
			if (p == NULL || !CFStringGetCString(p, buf, sizeof buf, kCFStringEncodingUTF8)) {
				buf[0] = 0;
			}
			if (ino != NULL) {
				CFNumberGetValue(ino, kCFNumberSInt64Type, &inode);
			}
		} else {
			path = ((char **)paths)[i];
		}
		s7event(h, path, flags[i], ids[i], inode);
	}
	s7batch(h);
}

// s7open watches the newline separated roots. With share it delivers on the
// queue of that stream.
struct s7stream *s7open(const char *roots, uint64_t since, double latency, uint32_t flags, uintptr_t h, struct s7stream *share) {
	CFStringRef joined = CFStringCreateWithCString(NULL, roots, kCFStringEncodingUTF8);
	CFArrayRef arr = CFStringCreateArrayBySeparatingStrings(NULL, joined, CFSTR("\n"));
	uintptr_t info = (h << 1) | ((flags & kFSEventStreamCreateFlagUseCFTypes) ? 1 : 0);
	FSEventStreamContext ctx = {0, (void *)info, NULL, NULL, NULL};
	FSEventStreamRef ref = FSEventStreamCreate(NULL, s7callback, &ctx, arr, since, latency, flags);
	CFRelease(arr);
	CFRelease(joined);
	if (ref == NULL) {
		return NULL;
	}
	struct s7stream *s = malloc(sizeof *s);
	s->ref = ref;
	if (share != NULL) {
		dispatch_retain(share->queue);
		s->queue = share->queue;
	} else {
		s->queue = dispatch_queue_create("s7", DISPATCH_QUEUE_SERIAL);
	}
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

void s7flush(struct s7stream *s) { FSEventStreamFlushSync(s->ref); }

uint64_t s7latest(struct s7stream *s) { return FSEventStreamGetLatestEventId(s->ref); }

static void s7noop(void *unused) {}

void s7close(struct s7stream *s) {
	FSEventStreamStop(s->ref);
	FSEventStreamInvalidate(s->ref);
	// Wait for a callback that is still running.
	dispatch_sync_f(s->queue, NULL, s7noop);
	FSEventStreamRelease(s->ref);
	dispatch_release(s->queue);
	free(s);
}

uint64_t s7current(void) { return FSEventsGetCurrentEventId(); }

int s7uuid(const char *path, char *out, size_t size) {
	struct stat st;
	if (stat(path, &st) != 0) {
		return 0;
	}
	CFUUIDRef u = FSEventsCopyUUIDForDevice(st.st_dev);
	if (u == NULL) {
		return 0;
	}
	CFStringRef str = CFUUIDCreateString(NULL, u);
	int ok = CFStringGetCString(str, out, (CFIndex)size, kCFStringEncodingUTF8);
	CFRelease(str);
	CFRelease(u);
	return ok;
}
