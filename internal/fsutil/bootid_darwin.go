package fsutil

import "golang.org/x/sys/unix"

// BootID names the running boot of this machine: it differs after every
// restart, and only then.
func BootID() (string, error) {
	return unix.Sysctl("kern.bootsessionuuid")
}
