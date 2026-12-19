package logs

import "golang.org/x/sys/unix"

const dirSearchFlags = unix.O_SEARCH | unix.O_DIRECTORY | unix.O_CLOEXEC
