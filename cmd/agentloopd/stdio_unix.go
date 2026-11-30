//go:build unix

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// protocolOut 把协议挪到 fd 1 的副本上，再让 fd 1 指向 stderr，直接写 fd 1 的依赖也碰不到协议。
func protocolOut() (*os.File, error) {
	fd, err := unix.FcntlInt(1, unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Dup2(2, 1); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "protocol"), nil
}
