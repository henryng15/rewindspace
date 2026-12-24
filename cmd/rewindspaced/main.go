// Command rewindspaced is the Rewindspace daemon.
package main

import (
	"flag"
	"fmt"
	"os"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("rewindspaced", version)
		return
	}
	flag.Usage()
	os.Exit(2)
}
