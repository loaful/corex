package logs

import "golang.org/x/sys/unix"

const dirSearchFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
