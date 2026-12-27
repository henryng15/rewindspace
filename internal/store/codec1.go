//go:build rws_codec1

package store

// Built with the rws_codec1 tag, the zstd codec runs one encoder and one
// decoder (the benchmark of T1.5.4, bench/results).
func init() { codecConcurrency = 1 }
