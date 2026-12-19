package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// FileKey names one version of a file: a file renamed over, rewritten, or
// touched since has another (its inode, size, or change time differ).
type FileKey struct {
	Dev   uint64 `json:"dev"`
	Ino   uint64 `json:"ino"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime_ns"`
	Ctime int64  `json:"ctime_ns"`
}

func fileKeyOf(st *unix.Stat_t) FileKey {
	return FileKey{Dev: uint64(st.Dev), Ino: st.Ino, Size: st.Size, Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano()}
}

// StatKey is the FileKey of the file at path, not following a last
// symbolic link.
func StatKey(path string) (FileKey, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return FileKey{}, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return fileKeyOf(&st), nil
}

// FileKeyOf is the FileKey of the open file f.
func FileKeyOf(f *os.File) (FileKey, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return FileKey{}, &os.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	return fileKeyOf(&st), nil
}
