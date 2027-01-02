// Package macos watches files on macOS through FSEvents. It is the only
// package of Rewindspace that uses cgo (ADR 0007). The record type, its flags
// and the record queue are plain Go, so code that reads records builds and is
// tested on Linux; Open exists only on darwin and needs cgo.
package macos
