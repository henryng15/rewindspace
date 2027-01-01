//go:build !darwin

package doctor

import (
	"io/fs"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// noMount is the error of a path no line of the mount table covers.
const noMount = "no mount in /proc/self/mounts holds this path"

func addKernel(fsys fs.FS, add func(name, value string, problem bool)) {
	if k, err := parseFile(fsys, ParseProcVersion, "proc/version"); err != nil {
		add("kernel", unknown(err), true)
		add("wsl", unknown(err), true)
	} else {
		add("kernel", k.Release, false)
		add("wsl", yesNo(k.WSL), false)
	}
}

func mountTable(fsys fs.FS) ([]mounts.Mount, error) {
	return parseFile(fsys, mounts.Parse, "proc/self/mounts")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
