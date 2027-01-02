//go:build !darwin

package store

// fullSyncPragmas is empty: fsync already reaches stable storage here.
var fullSyncPragmas []string
