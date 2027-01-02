package main

// rws purge (T1.6.3, P1-FR-83): deletes the history of one workspace, or
// of all, after the user types yes on a terminal. That stops a pipe or a
// plain script from confirming; it does not stop a determined local
// process, which can get a pty or call the daemon's socket (docs/03
// threat model: "Partly").

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/proto"
)

// stdin and isTerminal are vars so tests can answer the prompt.
var (
	stdin      io.Reader = os.Stdin
	isTerminal           = func() bool {
		_, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), ioctlGetTermios)
		return err == nil
	}
)

// prepareTimeout bounds history.purge.prepare, which waits for the
// registry's lock and sizes every history; purgeTimeout bounds
// history.purge, which stops the capture of each workspace and removes its
// history. The extension uses the same. Vars so tests can shorten them.
var (
	prepareTimeout = 30 * time.Second
	purgeTimeout   = 10 * time.Minute
)

// purgeCommand is rws purge.
func purgeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rws purge", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	workspace := flags.String("workspace", "", "the protected folder whose history to delete")
	all := flags.Bool("all", false, "delete the history of every protected folder")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || (*workspace == "") == !*all {
		flags.Usage()
		return 2
	}
	if !isTerminal() {
		fmt.Fprintln(stderr, "rws purge: asks you to confirm and needs a terminal on stdin; nothing was deleted")
		return 1
	}
	params := proto.HistoryPurgePrepareParams{All: *all}
	if *workspace != "" {
		root, err := filepath.Abs(*workspace)
		if err != nil {
			fmt.Fprintln(stderr, "rws purge:", err)
			return 1
		}
		params.Root = root
	}

	var prep proto.HistoryPurgePrepareResult
	if err := purgeCall(proto.MethodHistoryPurgePrepare, params, &prep, prepareTimeout); err != nil {
		fmt.Fprintln(stderr, "rws purge:", describe(err))
		return 1
	}
	if len(prep.Workspaces) == 0 {
		fmt.Fprintln(stdout, "There is no history to delete.")
		return 0
	}
	if *all {
		fmt.Fprintf(stdout, "Delete all history for %d %s?\n", len(prep.Workspaces), plural(len(prep.Workspaces), "folder"))
		for _, w := range prep.Workspaces {
			switch {
			case w.Root == "":
				fmt.Fprintf(stdout, "  history %s, of no protected folder\n", w.WorkspaceID)
			case w.Unregistered:
				fmt.Fprintf(stdout, "  history of %s, no longer protected\n", w.Root)
			default:
				fmt.Fprintf(stdout, "  %s\n", w.Root)
			}
		}
	} else {
		fmt.Fprintf(stdout, "Delete all history for %s?\n", prep.Workspaces[0].Root)
	}
	fmt.Fprintf(stdout, "%s of versions will be deleted. This cannot be undone.\nType yes to delete: ", formatBytes(prep.Bytes))
	answer, _ := bufio.NewReader(stdin).ReadString('\n')
	if strings.TrimSpace(answer) != "yes" {
		fmt.Fprintln(stdout, "\nNothing was deleted.")
		return 1
	}

	p := proto.HistoryPurgeParams{All: *all, ConfirmToken: prep.ConfirmToken}
	if !*all {
		p.WorkspaceID = prep.Workspaces[0].WorkspaceID
	}
	if err := purgeCall(proto.MethodHistoryPurge, p, &proto.HistoryPurgeResult{}, purgeTimeout); err != nil {
		fmt.Fprintln(stderr, "rws purge:", describe(err))
		return 1
	}
	if *all {
		fmt.Fprintln(stdout, "Deleted all history. Files in the folders were not changed.")
	} else {
		fmt.Fprintf(stdout, "Deleted all history for %s. Files in the folder were not changed.\n", prep.Workspaces[0].Root)
	}
	return 0
}

// purgeCall makes one call on a new connection, which waits at most
// timeout for it. Each call has its own connection, so the time the user
// takes to answer does not count.
func purgeCall(method string, params, result any, timeout time.Duration) error {
	c, _, err := hello()
	if err != nil {
		return err
	}
	defer c.conn.Close()
	c.conn.SetDeadline(time.Now().Add(timeout))
	return c.call(method, params, result)
}

// formatBytes writes n as EXPERIENCE does: "1.2 GiB", "340 MiB".
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d %s", n, plural(int(n), "byte"))
	}
	v, i := float64(n)/unit, 0
	for ; v >= unit && i < 3; i++ {
		v /= unit
	}
	return fmt.Sprintf("%.1f %s", v, []string{"KiB", "MiB", "GiB", "TiB"}[i])
}

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}
