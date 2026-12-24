// Command rewindspaced is the Rewindspace daemon. It runs in the foreground;
// the extension starts it detached (docs/02-architecture.md section 2.1).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/henryng15/rewindspace/internal/daemon"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

// exitAlreadyRunning is the exit code when another daemon holds the lock
// (P0-FR-02).
const exitAlreadyRunning = 3

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("rewindspaced", version)
		return
	}
	if flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}

	paths, err := daemon.DefaultPaths(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rewindspaced:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	// After the first signal, restore the default action, so a second one
	// ends the daemon at once instead of waiting for the shutdown grace.
	// The next daemon removes the socket file left behind.
	context.AfterFunc(ctx, stop)
	err = daemon.Run(ctx, paths, version)
	stop()

	var running *daemon.AlreadyRunningError
	switch {
	case errors.As(err, &running):
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitAlreadyRunning)
	case err != nil:
		fmt.Fprintln(os.Stderr, "rewindspaced:", err)
		os.Exit(1)
	}
}
