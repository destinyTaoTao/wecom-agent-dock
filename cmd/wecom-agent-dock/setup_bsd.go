//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package main

import "golang.org/x/sys/unix"

const readTermios = unix.TIOCGETA
const writeTermios = unix.TIOCSETA
