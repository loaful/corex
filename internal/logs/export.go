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
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/out"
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
	outPath, err := checkOut(r.Out, r.StateHome)
	if err != nil {
		return ExportResult{}, err
	}
	files, err := r.Query.files(r.Logs)
	if err != nil {
		return ExportResult{}, err
	}
	filtered := !r.Query.Since.IsZero() || r.Query.Handle != ""
	res := ExportResult{Out: outPath, Files: []BundledFile{}}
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
	n, err := writeBundle(outPath, m)
	if err != nil {
		return ExportResult{}, err
	}
	res.Written, res.Bytes = true, n
	return res, nil
}

// checkOut is out made absolute, refused inside the state directory
// (failed_precondition) or when something is there already (conflict).
func checkOut(out, stateHome string) (string, error) {
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fault.New(fault.InvalidInput, "--out %s: its directory does not exist", abs).With("path", abs)
	}
	real := filepath.Join(parent, filepath.Base(abs))
	stateAbs, err := filepath.Abs(stateHome)
	if err != nil {
		return "", err
	}
	if fsutil.ContainsPath(resolveExisting(stateAbs), real) || fsutil.ContainsPath(stateAbs, abs) {
		return "", fault.New(fault.FailedPrecondition, "--out %s is inside the state directory %s; write the bundle elsewhere", abs, stateHome).
			With("reason", "inside_state_dir").With("path", abs)
	}
	if _, err := os.Lstat(abs); err == nil {
		return "", existsError(abs)
	}
	return abs, nil
}

func existsError(path string) error {
	return fault.New(fault.Conflict, "--out %s exists; name a new file", path).With("reason", "exists").With("path", path)
}

// resolveExisting is p with symlinks resolved as far as it exists, the
// rest joined on unresolved.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest)
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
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

// writeBundle creates path (O_EXCL, 0600) and writes the archive to it,
// removing it again on any failure; it returns the archive's size.
func writeBundle(path string, m Manifest) (int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return 0, existsError(path)
	}
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(path)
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
