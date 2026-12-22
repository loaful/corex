package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// InstanceOf is the FileInstance of the open file f.
func InstanceOf(f *os.File) (FileInstance, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return FileInstance{}, &os.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	return FileInstance{Ino: st.Ino, Birth: st.Btim.Nano()}, nil
}
