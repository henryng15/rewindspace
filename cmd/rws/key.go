package main

// rws key export and rws key import (T1.6.6, phase 1 section 5.9). Losing
// the master key means losing the history; an export is a copy of the key
// that the user keeps elsewhere, and an import puts it back on a store
// whose key is lost. Neither prints the key.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/henryng15/rewindspace/internal/daemon"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// keychain is the keychain the key commands use; tests replace it, so
// they never reach the user's real one.
var keychain store.Keychain = store.OSKeychain{}

// keyCommand is rws key.
func keyCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[1] == "" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "export":
		return keyExport(args[1], stdout, stderr)
	case "import":
		return keyImport(args[1], stdout, stderr)
	}
	fmt.Fprint(stderr, usage)
	return 2
}

// keyStoreID finds the data directory and the id of its store. It prints
// why when there is none and returns ok false.
func keyStoreID(name string, stderr io.Writer) (paths daemon.Paths, id string, ok bool) {
	paths, err := daemon.DefaultPaths(os.Getenv)
	if err == nil && paths.DataDir == "" {
		err = errors.New("cannot find the data directory: set HOME or XDG_DATA_HOME")
	}
	if err != nil {
		fmt.Fprintf(stderr, "rws key %s: %v\n", name, err)
		return paths, "", false
	}
	id, reason, err := daemon.CheckStore(paths.DataDir)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "rws key %s: cannot read the store: %v\n", name, err)
	case reason == proto.StoreTOMLInvalid:
		fmt.Fprintf(stderr, "rws key %s: the store is damaged: store.toml is not valid (%s)\n", name, filepath.Join(paths.DataDir, "store.toml"))
	case reason == proto.StoreTOMLMissing:
		fmt.Fprintf(stderr, "rws key %s: the store is damaged: store.toml is missing, but %s holds data\n", name, paths.DataDir)
	case id == "":
		fmt.Fprintf(stderr, "rws key %s: there is no store yet in %s\n", name, paths.DataDir)
	default:
		return paths, id, true
	}
	return paths, "", false
}

// keyExport is rws key export: it writes the master key to a new file
// after the user types yes on a terminal.
func keyExport(arg string, stdout, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "rws key export: "+format+"\n", a...)
		return 1
	}
	if !isTerminal() {
		return fail("asks you to confirm and needs a terminal on stdin; nothing was written")
	}
	paths, id, ok := keyStoreID("export", stderr)
	if !ok {
		return 1
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return fail("%v", err)
	}
	if _, err := os.Lstat(abs); err == nil {
		return fail("%s already exists; name a new file", abs)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail("%v", err)
	}
	// The folder the file goes to, with its symlinks resolved, so a link
	// into a protected folder is found too (registered roots are real
	// paths).
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return fail("%v", err)
	}
	dest := filepath.Join(dir, filepath.Base(abs))
	// Inside the store, a copy defeats its purpose, and keys/master.key
	// next to a keychain marker makes the key unreadable.
	dataDir := paths.DataDir
	if real, err := filepath.EvalSymlinks(dataDir); err == nil {
		dataDir = real
	}
	if within(dataDir, dest) {
		return fail("%s is inside the Rewindspace store %s; choose a place outside it", abs, paths.DataDir)
	}
	root, err := protectedRootOf(paths.DataDir, dest)
	if err != nil {
		return fail("%v", err)
	}
	if root != "" {
		return fail("%s is inside the protected folder %s, whose history would keep the key; choose a place outside it", abs, root)
	}
	key, _, err := store.OpenMasterKey(paths.DataDir, id, keychain)
	if err != nil {
		return fail("cannot read the master key: %v", err)
	}

	fmt.Fprintf(stdout, "Write the master key of your Rewindspace history to %s?\n", abs)
	fmt.Fprintln(stdout, "Anyone who has this file can read the history of every protected folder. Keep it private, and away from this computer.")
	fmt.Fprint(stdout, "Type yes to write it: ")
	answer, _ := bufio.NewReader(stdin).ReadString('\n')
	if strings.TrimSpace(answer) != "yes" {
		fmt.Fprintln(stdout, "\nNothing was written.")
		return 1
	}
	if err := store.WriteKeyFile(dest, key); errors.Is(err, fs.ErrExist) {
		return fail("%s already exists; name a new file", abs)
	} else if err != nil {
		return fail("cannot write %s: %v", abs, err)
	}
	fmt.Fprintf(stdout, "Wrote the master key to %s. If the key of this store is lost, rws key import %s puts it back.\n", abs, abs)
	// FAT and exFAT ignore the mode: the mount decides who can read it.
	if fi, err := os.Stat(dest); err == nil && fi.Mode().Perm() != 0o600 {
		fmt.Fprintf(stdout, "Warning: the file has mode %04o, not 0600, because its filesystem does not keep file modes; anyone who can read that disk can read the key. Keep the disk safe.\n", fi.Mode().Perm())
	}
	return 0
}

// within reports whether path is dir or inside it; both are clean
// absolute paths.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// protectedRootOf returns the root of the workspace of the store in
// dataDir that holds path, or "" when none does. A workspace whose
// database cannot be read is skipped: it is not captured.
func protectedRootOf(dataDir, path string) (string, error) {
	wsDir := filepath.Join(dataDir, store.WorkspacesDirName)
	entries, err := os.ReadDir(wsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() || !daemon.ValidHexID(e.Name()) {
			continue
		}
		info, ok, err := store.ReadWorkspace(context.Background(), filepath.Join(wsDir, e.Name()))
		if err != nil || !ok {
			continue
		}
		if within(info.Root, path) {
			return info.Root, nil
		}
	}
	return "", nil
}

// keyImport is rws key import: it installs a file that rws key export
// wrote on a store whose key is lost. It holds the daemon lock, as rws
// fsck does, so it refuses while the daemon runs.
func keyImport(src string, stdout, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "rws key import: "+format+"\n", a...)
		return 1
	}
	paths, id, ok := keyStoreID("import", stderr)
	if !ok {
		return 1
	}
	lock, err := daemon.Lock(paths.StateDir)
	var running *daemon.AlreadyRunningError
	if errors.As(err, &running) {
		pid := "an unknown pid"
		if running.PID > 0 {
			pid = fmt.Sprint("pid ", running.PID)
		}
		return fail("the store is in use by %s (the daemon or another rws command): stop it first; nothing was changed", pid)
	}
	if err != nil {
		return fail("%v", err)
	}
	defer lock.Close()

	err = store.ImportMasterKey(paths.DataDir, id, keychain, src)
	switch {
	case errors.Is(err, store.ErrKeyImportUnfinished):
		return fail("%v", err)
	case errors.Is(err, store.ErrKeyCorrupt) && !errors.Is(err, store.ErrKeyNotLost):
		return fail("%s is not a key file that rws key export wrote, or it is damaged (%v); nothing was changed", src, err)
	case err != nil:
		return fail("%v; nothing was changed", err)
	}
	keyFile := filepath.Join(paths.DataDir, store.KeysDirName, store.KeyFileName)
	fmt.Fprintf(stdout, "Installed the key from %s as %s. Start Rewindspace again to use it. The key is now in a file, which every copy of the store folder includes.\n", src, keyFile)
	return 0
}
