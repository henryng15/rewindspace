package mounts

import "testing"

// statfs on the mount point of a server that stopped answering blocks, so
// For asks the kernel only about a path whose longest mount point prefix
// is "/", where the firmlinks start.
func TestForStatfsOnlyBelowRoot(t *testing.T) {
	list := []Mount{
		{Dir: "/", Type: "apfs", fsid: [2]int32{1, 0}},
		{Dir: "/System/Volumes/Data", Type: "apfs", fsid: [2]int32{2, 0}},
		{Dir: "/Users/u/share", Type: "smbfs", fsid: [2]int32{3, 0}},
	}
	old := fsidOf
	t.Cleanup(func() { fsidOf = old })
	var asked []string
	fsidOf = func(p string) ([2]int32, bool) {
		asked = append(asked, p)
		return [2]int32{2, 0}, true
	}
	for _, p := range []string{"/Users/u/share", "/Users/u/share/dir"} {
		if m, ok := For(list, p); !ok || m.Dir != "/Users/u/share" {
			t.Errorf("For(%q) = %+v, %v, want the share", p, m, ok)
		}
	}
	if len(asked) != 0 {
		t.Errorf("the kernel was asked about %q, below a mount point", asked)
	}
	if m, ok := For(list, "/Users/u/project"); !ok || m.Dir != "/System/Volumes/Data" {
		t.Errorf("through a firmlink: %+v, %v, want the Data volume", m, ok)
	}
}
