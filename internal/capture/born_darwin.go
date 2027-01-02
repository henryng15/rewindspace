package capture

// LstatBorn is the lstat of rel beneath root, with no link followed, and
// its birth time in ns, 0 when the filesystem does not give one. The
// worker asks it for a second read that found another content, to tell
// another file from the same one written (T1.2.26).
//
// On APFS setting an mtime older than the birth time moves the birth time
// back (S8), as a restore or a copy with its times does. The rules that
// read it (readHere) take only a birth time after a ctime as another file,
// so a moved one never does that, and APFS gives no inode number twice
// (S8), so another file has another inode.
func LstatBorn(root, rel string) (Stat, int64, error) {
	return Stat{}, 0, nil // not implemented
}
