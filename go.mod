module github.com/henryng15/rewindspace

go 1.27.0

toolchain go1.27.5

// npm packages may ship Go files (flatted does); keep ./... out of them.
ignore ./extension/node_modules

require (
	github.com/klauspost/compress v1.21.0
	golang.org/x/crypto v0.62.0
	pgregory.net/rapid v1.3.0
)

require golang.org/x/sys v0.51.0 // indirect
