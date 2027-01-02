package doctor

import "io/fs"

// Watches is the inotify check of Linux; darwin builds have no inotify.
func Watches(_ fs.FS, _ string, _, _ int) Item {
	return Item{Name: "inotify_watches", Value: notHere}
}
