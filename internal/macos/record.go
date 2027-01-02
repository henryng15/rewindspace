package macos

import "errors"

// ErrClosed is returned by Stream.Read once the stream is closed and its queue
// is empty.
var ErrClosed = errors.New("macos: stream closed")

// Record is one FSEvents event.
type Record struct {
	// Path is the path as FSEvents delivered it (resolved, not the form given
	// to Open). An empty Path marks a lost record, because the queue was full
	// or FSEvents gave a path that could not be read: Flags then has
	// MustScanSubDirs and UserDropped, and every watched path must be scanned.
	Path  string
	Flags uint32
	// ID is the FSEvents event id, 0 for RootChanged. A lost record has 0,
	// except that one for an unreadable path keeps the event's ID and Inode.
	ID uint64
	// Inode is the file id from the extended data, 0 if FSEvents gave none.
	Inode uint64
}

// Bits of Record.Flags, equal to kFSEventStreamEventFlag*. The flags of a file
// add up over time: they say to look at the path, not what happened last.
const (
	MustScanSubDirs uint32 = 1 << iota // events below Path were dropped
	UserDropped                        // dropped in this process
	KernelDropped                      // dropped in the kernel
	EventIDsWrapped                    // event ids started again
	_                                  // HistoryDone: no replay is used
	RootChanged                        // a watched path was moved or removed
	Mount                              // a volume was mounted at Path
	Unmount                            // a volume was unmounted at Path
	ItemCreated
	ItemRemoved
	ItemInodeMetaMod
	ItemRenamed
	ItemModified
	ItemFinderInfoMod
	ItemChangeOwner
	ItemXattrMod
	ItemIsFile
	ItemIsDir
	ItemIsSymlink
	_ // OwnEvent: the stream does not mark its own events
	ItemIsHardlink
	ItemIsLastHardlink
	ItemCloned
)
