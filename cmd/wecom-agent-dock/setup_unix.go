//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func hideConsoleInput(f *os.File) (func(), error) {
	fd := int(f.Fd())
	saved, err := unix.IoctlGetTermios(fd, readTermios)
	if err != nil {
		return nil, err
	}
	next := *saved
	next.Lflag &^= unix.ECHO | unix.ECHONL
	if err := unix.IoctlSetTermios(fd, writeTermios, &next); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(fd, writeTermios, saved) }, nil
}

// New directories are already created with mode 0700.
func restrictSetupDir(string) error { return nil }
