package logs

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"golang.org/x/sys/unix"
)

// ExportRequest asks for a debug bundle of the logs in Dir.
type ExportRequest struct {
	Logs      *Dir   // the open logs directory
	StateHome string // the state directory, which Out must lie outside
	UserHome  string // written as ~ in the manifest's state_dir
	Out       string // the .tar.gz to create; it must not exist
	Version   string // the corex version
	Now       time.Time
	Query     Query // Names, Since, and Handle select the lines
	DryRun    bool
}

// Manifest is the bundle's manifest.json.
type Manifest struct {
	CorexVersion string        `json:"corex_version"`
	CreatedAt    time.Time     `json:"created_at"`
	StateDir     string        `json:"state_dir"`
	Since        *time.Time    `json:"since,omitempty"`
	Handle       string        `json:"handle,omitempty"`
	Files        []BundledFile `json:"files"`
}

// BundledFile is one log in the bundle: its redacted, selected lines.
type BundledFile struct {
	Name       string    `json:"name"`
	Size       int64     `json:"size"`        // the bytes in the bundle
	SourceSize int64     `json:"source_size"` // the log's size on disk
	Modified   time.Time `json:"mtime"`
	SHA256     string    `json:"sha256"` // of the bytes in the bundle
	data       []byte
}

// ExportResult is what Export wrote, or with DryRun would write.
type ExportResult struct {
	Out     string        `json:"out"`
	Written bool          `json:"written"`
	Files   []BundledFile `json:"files"`
	Bytes   int64         `json:"bytes,omitempty"` // the archive's size
}

// Export writes a .tar.gz holding manifest.json and, under logs/, each
// selected log redacted line by line (only its selected lines when
// Since or Handle filter them). Out is refused inside the state directory
// and when it exists (exit 5); it is created 0600 with O_EXCL, and removed
// again when writing it fails. Nothing under the state directory is
// written.
func Export(r ExportRequest) (ExportResult, error) {
	dest, err := openOut(r.Out, r.StateHome)
	if err != nil {
		return ExportResult{}, err
	}
	defer dest.close()
	files, err := r.Query.files(r.Logs)
	if err != nil {
		return ExportResult{}, err
	}
	filtered := !r.Query.Since.IsZero() || r.Query.Handle != ""
	res := ExportResult{Out: dest.path, Files: []BundledFile{}}
	ps, err := r.Logs.passes(files)
	if err != nil {
		return ExportResult{}, err
	}
	bodies := make([]strings.Builder, len(ps))
	kept := make([]int, len(ps))
	err = r.Logs.scanAll(ps, func(sc scanned, text string) {
		p := ps[sc.pass]
		if !p.emit || !r.Query.selects(p.f, sc.at, sc.timed, sc.handle) {
			return
		}
		kept[sc.pass]++
		bodies[sc.pass].WriteString(text)
		if sc.newline {
			bodies[sc.pass].WriteByte('\n')
		}
	})
	if err != nil {
		return ExportResult{}, err
	}
	for i, p := range ps {
		if !p.emit || filtered && kept[i] == 0 && len(r.Query.Names) == 0 {
			continue
		}
		f := p.f
		data := []byte(bodies[i].String())
		sum := sha256.Sum256(data)
		res.Files = append(res.Files, BundledFile{Name: f.Name, Size: int64(len(data)), SourceSize: f.Size,
			Modified: f.Modified, SHA256: hex.EncodeToString(sum[:]), data: data})
	}
	if r.DryRun {
		return res, nil
	}
	m := Manifest{CorexVersion: r.Version, CreatedAt: r.Now.UTC(), StateDir: tildeHome(r.StateHome, r.UserHome),
		Handle: r.Query.Handle, Files: res.Files}
	if !r.Query.Since.IsZero() {
		s := r.Query.Since.UTC()
		m.Since = &s
	}
	n, err := dest.write(m)
	if err != nil {
		return ExportResult{}, err
	}
	res.Written, res.Bytes = true, n
	return res, nil
}

// destination is the bundle's place: its directory, opened once, and its
// name there. Every check and the write go through the opened directory.
type destination struct {
	root     *os.Root
	dir      *os.File // the same directory, for walking its ancestors
	name     string
	path     string // as the user named it, made absolute
	stateAbs string
}

func (d *destination) close() {
	d.dir.Close()
	d.root.Close()
}

func (d *destination) inside() error {
	return fault.New(fault.FailedPrecondition, "--out %s is inside the state directory %s; write the bundle elsewhere", d.path, d.stateAbs).
		With("reason", "inside_state_dir").With("path", d.path)
}

// openOut opens out's directory and checks the bundle may be made there:
// not inside the state directory (failed_precondition), judged by the
// identity of the opened directory and each of its ancestors, so neither a
// symlink nor another spelling on a case-insensitive volume gets in; and
// not over anything that exists (conflict).
func openOut(out, stateHome string) (*destination, error) {
	abs, err := filepath.Abs(out)
	if err != nil {
		return nil, err
	}
	stateAbs, err := filepath.Abs(stateHome)
	if err != nil {
		return nil, err
	}
	d := &destination{name: filepath.Base(abs), path: abs, stateAbs: stateAbs}
	if fsutil.ContainsPath(stateAbs, abs) {
		return nil, d.inside() // the state directory need not exist yet
	}
	dir := filepath.Dir(abs)
	if d.root, err = os.OpenRoot(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fault.New(fault.InvalidInput, "--out %s: its directory does not exist", abs).With("path", abs)
		}
		return nil, err
	}
	if d.dir, err = d.root.Open("."); err != nil {
		d.root.Close()
		return nil, err
	}
	if err := d.check(); err != nil {
		d.close()
		return nil, err
	}
	if _, err := d.root.Lstat(d.name); err == nil {
		d.close()
		return nil, existsError(abs)
	} else if !errors.Is(err, os.ErrNotExist) {
		d.close()
		return nil, err
	}
	return d, nil
}

// checkDir refuses (failed_precondition) when the opened output directory is
// the state directory or lies below it, failing closed on ancestry errors.
func (d *destination) checkDir() error {
	state, ok, err := d.stateStat()
	if err != nil || !ok {
		return err
	}
	if inside, err := underDir(int(d.dir.Fd()), state); err != nil {
		return err
	} else if inside {
		return d.inside()
	}
	return nil
}

// check refuses (failed_precondition) when the opened directory, or the
// name in it (following symlinks), is the state directory or lies below it.
// It walks open directory descriptors (.. after ..), never paths, so a
// directory renamed into the state directory after it was opened is caught.
func (d *destination) check() error {
	state, ok, err := d.stateStat()
	if err != nil || !ok {
		return err
	}
	dirfd := int(d.dir.Fd())
	if inside, err := underDir(dirfd, state); err != nil {
		return err
	} else if inside {
		return d.inside()
	}
	if inside, err := nameInside(dirfd, d.name, state); err != nil {
		return err
	} else if inside {
		return d.inside()
	}
	return nil
}

func (d *destination) stateStat() (unix.Stat_t, bool, error) {
	var state unix.Stat_t
	if err := unix.Stat(d.stateAbs, &state); errors.Is(err, unix.ENOENT) {
		return unix.Stat_t{}, false, nil
	} else if err != nil {
		return unix.Stat_t{}, false, err
	}
	return state, true, nil
}

// dirSearchFlags opens a directory for traversal and fstat without requiring
// read permission: O_SEARCH on Darwin and O_PATH on Linux.
var dirSearchFlags = openDirSearchFlags()

func openDirSearchFlags() int {
	const (
		darwinOSearch = 0x40100000 // <sys/fcntl.h> O_SEARCH (O_EXEC | O_DIRECTORY)
		linuxOPath    = 0x200000   // <asm-generic/fcntl.h> O_PATH (010000000)
	)
	switch runtime.GOOS {
	case "darwin":
		return darwinOSearch | unix.O_DIRECTORY | unix.O_CLOEXEC
	case "linux":
		switch runtime.GOARCH {
		case "amd64", "arm64", "386", "arm", "riscv64", "ppc64le", "s390x", "mips64":
			return linuxOPath | unix.O_DIRECTORY | unix.O_CLOEXEC
		}
	}
	return unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
}

func sameFile(a, b unix.Stat_t) bool {
	return uint64(a.Dev) == uint64(b.Dev) && uint64(a.Ino) == uint64(b.Ino)
}

// underDir reports whether the open directory dirfd is target or lies below
// it, walking .. through open descriptors. It does not close dirfd.
func underDir(dirfd int, target unix.Stat_t) (bool, error) {
	fd, err := unix.Dup(dirfd)
	if err != nil {
		return false, err
	}
	defer func() { unix.Close(fd) }()
	for {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return false, err
		}
		if sameFile(st, target) {
			return true, nil
		}
		parent, err := unix.Openat(fd, "..", dirSearchFlags, 0)
		if err != nil {
			return false, err
		}
		var ps unix.Stat_t
		if err := unix.Fstat(parent, &ps); err != nil {
			unix.Close(parent)
			return false, err
		}
		unix.Close(fd)
		fd = parent
		if sameFile(ps, st) {
			return false, nil // the filesystem's root: its .. is itself
		}
	}
}

// nameInside reports whether name inside dirfd is state or resolves to
// (or inside) state. For an existing entry whose target ancestry cannot be
// probed (e.g. permission denied on an unrelated target), it returns false
// so the caller still refuses the existing name with conflict (exists).
func nameInside(dirfd int, name string, state unix.Stat_t) (bool, error) {
	var lst unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &lst, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if sameFile(lst, state) {
		return true, nil
	}
	switch lst.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		tfd, err := unix.Openat(dirfd, name, dirSearchFlags, 0)
		if err != nil {
			return false, nil
		}
		defer unix.Close(tfd)
		inside, err := underDir(tfd, state)
		if err != nil {
			return false, nil
		}
		return inside, nil
	case unix.S_IFLNK:
		return symlinkInside(dirfd, name, state)
	default:
		return false, nil
	}
}

// symlinkInside reports whether the symbolic link name inside dirfd resolves
// to state or to a path inside state. Target-inspection failures return
// false, nil so the existing link is still refused with conflict (exists).
func symlinkInside(dirfd int, name string, state unix.Stat_t) (bool, error) {
	// Fast path: let the kernel resolve existing directory targets directly.
	var target unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &target, 0); err == nil {
		if sameFile(target, state) {
			return true, nil
		}
		if target.Mode&unix.S_IFMT == unix.S_IFDIR {
			if tfd, err := unix.Openat(dirfd, name, dirSearchFlags, 0); err == nil {
				defer unix.Close(tfd)
				if inside, err := underDir(tfd, state); err == nil {
					return inside, nil
				}
			}
		}
	}
	// Resolve symlink components relative to dirfd, carrying remaining
	// suffixes across intermediate symlink expansions so paths that pass
	// through state and escape via .. are classified at their actual target.
	const (
		maxHops    = 40
		maxPending = 4096
	)
	curFD, err := unix.Dup(dirfd)
	if err != nil {
		return false, err
	}
	defer func() { unix.Close(curFD) }()

	pending := []string{name}
	hops := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if err := replaceDirFD(&curFD, ".."); err != nil {
				return false, nil
			}
			continue
		}
		var st unix.Stat_t
		err := unix.Fstatat(curFD, comp, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EACCES) {
			if slices.Contains(pending, "..") {
				return false, nil
			}
			var curST unix.Stat_t
			if unix.Fstat(curFD, &curST) == nil && sameFile(curST, state) {
				return true, nil
			}
			if errors.Is(err, unix.ENOENT) {
				inside, uerr := underDir(curFD, state)
				if uerr != nil {
					return false, nil
				}
				return inside, nil
			}
			return false, nil
		}
		if err != nil {
			return false, nil
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			hops++
			if hops > maxHops {
				return false, nil
			}
			link, err := readlinkat(curFD, comp)
			if err != nil || link == "" {
				return false, nil
			}
			if strings.HasPrefix(link, "/") {
				if err := replaceDirFD(&curFD, "/"); err != nil {
					return false, nil
				}
			}
			parts := splitLinkParts(link)
			if len(parts)+len(pending) > maxPending {
				return false, nil
			}
			pending = append(parts, pending...)
			continue
		}
		if len(pending) == 0 {
			if sameFile(st, state) {
				return true, nil
			}
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				if tfd, err := unix.Openat(curFD, comp, dirSearchFlags, 0); err == nil {
					inside, uerr := underDir(tfd, state)
					unix.Close(tfd)
					if uerr == nil {
						return inside, nil
					}
				}
			}
			inside, err := underDir(curFD, state)
			if err != nil {
				return false, nil
			}
			return inside, nil
		}
		// Intermediate non-symlink component: must be a traversable directory.
		if err := replaceDirFD(&curFD, comp); err != nil {
			if sameFile(st, state) && !slices.Contains(pending, "..") {
				return true, nil
			}
			return false, nil
		}
	}
	inside, err := underDir(curFD, state)
	if err != nil {
		return false, nil
	}
	return inside, nil
}

func splitLinkParts(link string) []string {
	var parts []string
	for _, p := range strings.Split(link, "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	return parts
}

func replaceDirFD(curFD *int, path string) error {
	nextFD, err := unix.Openat(*curFD, path, dirSearchFlags, 0)
	if err != nil {
		return err
	}
	unix.Close(*curFD)
	*curFD = nextFD
	return nil
}

func readlinkat(dirfd int, name string) (string, error) {
	for size := 128; size <= 1<<16; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(dirfd, name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
	}
	return "", unix.ENAMETOOLONG
}

func existsError(path string) error {
	return fault.New(fault.Conflict, "--out %s exists; name a new file", path).With("reason", "exists").With("path", path)
}

// tildeHome writes home's prefix of path as ~.
func tildeHome(path, home string) string {
	if home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, strings.TrimSuffix(home, "/")+"/"); ok {
		return "~/" + rest
	}
	return path
}

// write creates the bundle in the opened directory (O_EXCL, 0600) and
// writes the archive to it, checking the directory's ancestry again right
// before the file is made and after it is written; on any failure the file
// is removed through the same directory. It returns the archive's size.
func (d *destination) write(m Manifest) (int64, error) {
	if err := d.check(); err != nil {
		return 0, err
	}
	f, err := d.root.OpenFile(d.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return 0, existsError(d.path)
	}
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			d.root.Remove(d.name)
		}
	}()
	if err := archive(f, m); err != nil {
		return 0, err
	}
	if err := fsutil.Sync(f); err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := d.checkDir(); err != nil {
		return 0, err
	}
	ok = true
	return st.Size(), nil
}

func archive(w io.Writer, m Manifest) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	manifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	put := func(name string, mtime time.Time, data []byte) error {
		// Built by hand: no uid, gid, or user names of this machine.
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: mtime.Truncate(time.Second), Format: tar.FormatPAX}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := put("manifest.json", m.CreatedAt, append(manifest, '\n')); err != nil {
		return err
	}
	for _, f := range m.Files {
		if err := put("logs/"+f.Name, f.Modified, f.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}
