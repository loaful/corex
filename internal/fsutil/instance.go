package fsutil

// FileInstance names one creation of a file for as long as it exists: the
// same through writes, truncation, renames, and restarts, where FileKey names
// one version of its content. A file created again at the same path, copied,
// or restored from a backup is another instance. Birth is 0 on a filesystem
// that keeps no birth time, where an inode number given out again is then
// taken for the file that had it before.
type FileInstance struct {
	Ino   uint64 `json:"ino"`
	Birth int64  `json:"birth_ns"`
}
