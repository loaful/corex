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
	"strings"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/out"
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
	var red out.LineRedactor
	for _, p := range ps {
		if p.fresh {
			red = out.LineRedactor{}
		}
		f := p.f
		var b strings.Builder
		kept := 0
		err := r.Logs.scan(f, &red, func(_ int, text string, at time.Time, timed bool, handle string, newline bool) {
			if !p.emit || !r.Query.selects(f, at, timed, handle) {
				return
			}
			kept++
			b.WriteString(text)
			if newline {
				b.WriteByte('\n')
			}
		})
		if err != nil {
			return ExportResult{}, err
		}
		if !p.emit || filtered && kept == 0 && len(r.Query.Names) == 0 {
			continue
		}
		data := []byte(b.String())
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

// check refuses (failed_precondition) when the opened directory, or the
// name in it, is the state directory or lies below it. It walks the opened
// directory's own ancestors (.. after ..), never its path, so a directory
// renamed into the state directory after it was opened is caught.
func (d *destination) check() error {
	var state unix.Stat_t
	if err := unix.Stat(d.stateAbs, &state); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return err
	}
	if named, err := d.root.Lstat(d.name); err == nil {
		if st, ok := named.Sys().(*syscall.Stat_t); ok && uint64(st.Dev) == uint64(state.Dev) && uint64(st.Ino) == uint64(state.Ino) {
			return d.inside()
		}
	}
	fd, err := unix.Dup(int(d.dir.Fd()))
	if err != nil {
		return err
	}
	defer func() { unix.Close(fd) }()
	for {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if uint64(st.Dev) == uint64(state.Dev) && st.Ino == state.Ino {
			return d.inside()
		}
		parent, err := unix.Openat(fd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		var ps unix.Stat_t
		if err := unix.Fstat(parent, &ps); err != nil {
			unix.Close(parent)
			return err
		}
		unix.Close(fd)
		fd = parent
		if uint64(ps.Dev) == uint64(st.Dev) && ps.Ino == st.Ino {
			return nil // the filesystem's root: its .. is itself
		}
	}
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
	if err := f.Sync(); err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := d.check(); err != nil {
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
