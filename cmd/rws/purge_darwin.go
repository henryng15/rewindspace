package main

import "golang.org/x/sys/unix"

// ioctlGetTermios reads the terminal settings, which only a terminal has.
const ioctlGetTermios = unix.TIOCGETA
