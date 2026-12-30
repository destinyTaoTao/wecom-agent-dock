//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockEditConfig(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	var info unix.Stat_t
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil || unix.Fstat(int(f.Fd()), &info) != nil || info.Nlink != 1 || int(info.Uid) != os.Geteuid() {
		f.Close()
		return nil, errEditChanged
	}
	return f, nil
}

func protectEditConfig(current, temp *os.File) error { return temp.Chmod(0600) }
