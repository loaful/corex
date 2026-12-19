//go:build !darwin && !linux

package logs

import "golang.org/x/sys/unix"

const dirSearchFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
