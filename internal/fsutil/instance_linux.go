package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// InstanceOf is the FileInstance of the open file f.
func InstanceOf(f *os.File) (FileInstance, error) {
	var st unix.Statx_t
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_INO|unix.STATX_BTIME, &st); err != nil {
		return FileInstance{}, &os.PathError{Op: "statx", Path: f.Name(), Err: err}
	}
	x := FileInstance{Ino: st.Ino}
	if st.Mask&unix.STATX_BTIME != 0 {
		x.Birth = st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
	}
	return x, nil
}
