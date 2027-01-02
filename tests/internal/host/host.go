// Package host holds what the daemon suites under tests/ need from the
// system and that differs between Linux and macOS (T1.10.6): the mount
// table, and how a daemon ends when its test process dies.
package host
