package doctor

import (
	"io/fs"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// noMount is the error of a path no mounted filesystem covers.
const noMount = "no mounted filesystem holds this path"

func addKernel(_ fs.FS, add func(name, value string, problem bool)) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		add("kernel", unknown(err), true)
	} else {
		add("kernel", "Darwin "+unix.ByteSliceToString(u.Release[:]), false)
	}
	add("wsl", notHere, false)
}

func mountTable(fs.FS) ([]mounts.Mount, error) { return mounts.Table() }
