// Command rws is the Rewindspace command line tool.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

const usage = `Usage:
  rws status          show the running daemon
  rws doctor [path]   check this machine and the filesystem of path
                      (default: the current directory)
  rws fsck [--reindex]
                      check every workspace store (stop the daemon
                      first); --reindex rebuilds the object index from
                      the packs before the check
  rws purge --workspace <path> | --all
                      delete the history of a protected folder, or of
                      all of them, after you type yes on a terminal
  rws key export <file>
                      write the master key to a new file, after you
                      type yes on a terminal; anyone who has the file
                      can read the history
  rws key import <file>
                      install a file that rws key export wrote, on a
                      store whose key is lost (stop the daemon first)
  rws --version       print the version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one command and returns the exit code: 0 on success, 1 when
// the command fails or finds a problem, 2 on a usage error.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rws", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, "rws", version)
		return 0
	}
	switch cmd, rest := flags.Arg(0), flags.Args(); {
	case cmd == "status" && len(rest) == 1:
		return runStatus(stdout, stderr)
	case cmd == "purge":
		return purgeCommand(rest[1:], stdout, stderr)
	case cmd == "key":
		return keyCommand(rest[1:], stdout, stderr)
	case cmd == "fsck":
		return fsckCommand(rest[1:], stdout, stderr)
	case cmd == "doctor" && len(rest) <= 2:
		path := "."
		if len(rest) == 2 {
			path = rest[1]
		}
		return runDoctor(path, stdout, stderr)
	}
	flags.Usage()
	return 2
}

// fsckCommand parses the flags of rws fsck.
func fsckCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rws fsck", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	reindex := flags.Bool("reindex", false, "rebuild the object index from the packs first")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	return runFsck(*reindex, stdout, stderr)
}
