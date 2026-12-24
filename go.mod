module github.com/henryng15/rewindspace

go 1.27.0

toolchain go1.27.5

// npm packages may ship Go files (flatted does); keep ./... out of them.
ignore ./extension/node_modules
