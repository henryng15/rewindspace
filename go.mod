module github.com/henryng15/rewindspace

go 1.27.0

toolchain go1.27.5

// npm packages may ship Go files (flatted does); keep ./... out of them.
ignore ./extension/node_modules

require (
	github.com/klauspost/compress v1.21.0
	github.com/zalando/go-keyring v0.2.9
	github.com/zeebo/blake3 v0.3.0
	golang.org/x/crypto v0.62.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.45.0
	modernc.org/sqlite v1.64.0
	pgregory.net/rapid v1.3.0
)

require (
	github.com/danieljoos/wincred v1.2.3 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/godbus/dbus/v5 v5.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)
