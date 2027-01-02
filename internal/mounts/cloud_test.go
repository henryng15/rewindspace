package mounts

import "testing"

// T1.10.5: the folders of iCloud Drive and of the File Provider extensions.
func TestCloudFolder(t *testing.T) {
	const home = "/Users/dev"
	for p, want := range map[string]bool{
		"/Users/dev/Library/Mobile Documents":                           true,
		"/Users/dev/Library/Mobile Documents/com~apple~CloudDocs/app":   true,
		"/Users/dev/library/mobile documents/com~apple~CloudDocs":       true,
		"/Users/dev/Library/CloudStorage/Dropbox/app":                   true,
		"/Users/dev/Library/CloudStorage":                               true,
		"/Users/dev/Library/CloudStorageBackup":                         false,
		"/Users/dev/Library":                                            false,
		"/Users/dev/projects/app":                                       false,
		"/Users/dev/projects/Library/Mobile Documents":                  false,
		"/Users/other/Library/Mobile Documents/com~apple~CloudDocs/app": false,
	} {
		if got := CloudFolder(p, home); got != want {
			t.Errorf("CloudFolder(%q) = %v, want %v", p, got, want)
		}
	}
	if CloudFolder("/Library/CloudStorage/x", "") {
		t.Error("CloudFolder with no home = true")
	}
}
