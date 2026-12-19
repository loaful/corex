package logs

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// Reading never writes under the state directory: no directory is made, no
// lock taken, no log rotated, and no symlink followed (the logs directory
// itself, and each file, must be what they say).

// The kinds of log file List reports.
const (
	KindHooks    = "hooks"
	KindWatchdog = "watchdog"
	KindSummon   = "summon"
	KindBlocked  = "blocked"
	KindRevive   = "revive"
	KindTrust    = "trust"
	KindWaker    = "waker"
	KindWatch    = "watch"
	KindCrash    = "crash"
	KindRotated  = "rotated"
	KindOther    = "other"
)

// MaxLine is the most bytes of a line Show prints; a longer one is cut
// with a marker that says how long it was.
const MaxLine = 4 << 10

// File is one regular file directly in the logs directory.
type File struct {
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Handle   string    `json:"handle,omitempty"`  // a waker log's handle
	Session  string    `json:"session,omitempty"` // a watch log's session
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

var (
	fixedKinds = map[string]string{"hooks.log": KindHooks, "watchdog.log": KindWatchdog, "summon.log": KindSummon,
		"blocked.log": KindBlocked, "revive.log": KindRevive, "trust.log": KindTrust}
	handleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

// classify names a log file's kind from its name alone.
func classify(name string) File {
	f := File{Name: name, Kind: KindOther}
	switch base, isLog := strings.CutSuffix(name, ".log"); {
	case strings.HasSuffix(name, RotatedSuffix):
		f.Kind = KindRotated
	case fixedKinds[name] != "":
		f.Kind = fixedKinds[name]
	case strings.HasPrefix(name, "crash-") && strings.HasSuffix(name, ".txt"):
		f.Kind = KindCrash
	case isLog && strings.HasPrefix(base, "watch-") && len(base) > len("watch-"):
		f.Kind = KindWatch
		f.Session = strings.TrimPrefix(base, "watch-")
		if rest, ok := strings.CutPrefix(f.Session, "session_"); ok {
			f.Session = "session:" + rest // the watcher's file name spells ':' as '_'
		}
	case isLog && handleRe.MatchString(base):
		f.Kind = KindWaker
		f.Handle = base
	}
	return f
}

// Dir is an open logs directory. It is opened once, and every listing and
// read goes through that open directory, never its path again: a logs
// directory swapped for a symlink after it was opened changes nothing read.
// A Dir whose directory was missing lists nothing.
type Dir struct {
	path string
	root *os.Root // nil: the directory was missing
}

// OpenDir opens the logs directory at path. A missing directory is an
// empty Dir; one that is a symlink or not a directory is refused, as is one
// that changed between its check and its opening.
func OpenDir(path string) (*Dir, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Dir{path: path}, nil
	}
	if err != nil {
		return nil, err
	}
	notDir := func() error {
		return fault.New(fault.FailedPrecondition, "%s is not a directory (a symlink is not followed)", path).
			With("reason", "logs_not_a_directory").With("path", path)
	}
	if !st.IsDir() {
		return nil, notDir()
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(st, opened) {
		root.Close()
		return nil, notDir()
	}
	return &Dir{path: path, root: root}, nil
}

// Close releases the open directory.
func (d *Dir) Close() error {
	if d.root == nil {
		return nil
	}
	return d.root.Close()
}

// List is every regular file directly in the directory, by name; symlinks,
// directories, and other special files are skipped.
func (d *Dir) List() ([]File, error) {
	files := []File{}
	if d.root == nil {
		return files, nil
	}
	f, err := d.root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := d.root.Lstat(e.Name())
		if err != nil || !info.Mode().IsRegular() {
			continue // gone or replaced since the read
		}
		f := classify(e.Name())
		f.Size, f.Modified = info.Size(), info.ModTime().UTC()
		files = append(files, f)
	}
	return files, nil
}

// open opens the regular file name of the directory for reading, without
// following a symlink or blocking on a FIFO; nil when it is gone or is no
// longer a regular file.
func (d *Dir) open(name string) (*os.File, error) {
	if d.root == nil {
		return nil, nil
	}
	fd, err := d.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return nil, nil // rotated away or replaced by a symlink since the listing
	}
	if err != nil {
		return nil, err
	}
	// os.Root follows a symlink that stays inside it, O_NOFOLLOW or not: the
	// file opened must be the regular file the name itself is.
	st, err := fd.Stat()
	if err != nil {
		fd.Close()
		return nil, err
	}
	if named, lerr := d.root.Lstat(name); lerr != nil || !named.Mode().IsRegular() || !os.SameFile(st, named) {
		fd.Close()
		return nil, nil
	}
	return fd, nil
}

// Query selects log lines. The zero value selects every line of every file.
type Query struct {
	// Names are the files to read (default: every file List reports).
	Names []string
	// Since keeps lines at or after it; a line without a time is kept when
	// its file was modified at or after it.
	Since time.Time
	// Handle keeps every line of <Handle>.log (and its .1) and, in other
	// files, the JSON lines whose handle field is Handle.
	Handle string
	// Grep keeps lines whose redacted text holds it, ignoring case (Show).
	Grep string
	// Tail keeps the last Tail matching lines over all files by time (Show;
	// 0 keeps every one).
	Tail int
}

// Line is one log line as Show prints it: redacted, its control
// characters made visible, cut at MaxLine.
type Line struct {
	File string     `json:"file"`
	Line int        `json:"line"`
	At   *time.Time `json:"at"` // the line's own time, null when it has none
	Text string     `json:"text"`

	order time.Time // At, else the time of the line before it in its file
	rank  int       // the file's place in the selection
}

// files resolves q.Names against d's listing: each a bare name of a listed
// file, or every listed file when none is named.
func (q Query) files(d *Dir) ([]File, error) {
	all, err := d.List()
	if err != nil || len(q.Names) == 0 {
		return all, err
	}
	var sel []File
	for _, n := range q.Names {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, `/\`) {
			return nil, fault.New(fault.InvalidInput, "%q is not a log file name: name a file `corex logs list` shows", n).WithNext("corex logs list")
		}
		i := slices.IndexFunc(all, func(f File) bool { return f.Name == n })
		if i < 0 {
			return nil, fault.New(fault.NotFound, "no log file %s", out.Visible(n)).With("kind", "log").WithNext("corex logs list")
		}
		if !slices.ContainsFunc(sel, func(f File) bool { return f.Name == n }) {
			sel = append(sel, all[i])
		}
	}
	return sel, nil
}

// lineMeta is what a line says of itself: its time and, for a JSON line,
// its handle field.
func lineMeta(line string) (at time.Time, handle string, ok bool) {
	if strings.HasPrefix(line, "{") {
		var v struct {
			At     string `json:"at"`
			Handle string `json:"handle"`
		}
		if json.Unmarshal([]byte(line), &v) == nil {
			t, err := time.Parse(time.RFC3339, v.At)
			return t, v.Handle, err == nil
		}
		return time.Time{}, "", false
	}
	word := strings.TrimPrefix(line, "=== ") // an amq wake spawn banner
	if i := strings.IndexByte(word, ' '); i >= 0 {
		word = word[:i]
	}
	t, err := time.Parse(time.RFC3339, word)
	return t, "", err == nil
}

// scan reads f line by line, redacting each whole line (a private key
// block across lines included) before anything else looks at it, and hands
// each its line's number, redacted text, own time, JSON handle, and
// whether it ended in a newline.
func (d *Dir) scan(f File, red *out.LineRedactor, each func(n int, redacted string, at time.Time, timed bool, handle string, newline bool)) error {
	fd, err := d.open(f.Name)
	if fd == nil || err != nil {
		return err
	}
	defer fd.Close()
	br := bufio.NewReaderSize(fd, 64<<10)
	for n := 1; ; n++ {
		raw, err := br.ReadString('\n')
		if len(raw) > 0 {
			line, newline := strings.CutSuffix(raw, "\n")
			at, handle, timed := lineMeta(line)
			if timed {
				// A line with a time of its own is a new entry, never a
				// key block's body: a block cut short inside an earlier
				// entry ends there.
				*red = out.LineRedactor{}
			}
			each(n, red.Line(line), at, timed, handle, newline)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// pass is one file to scan: a selected file to show (emit), or the
// previous generation of one, scanned only to carry the redactor's state.
type pass struct {
	f     File
	emit  bool
	fresh bool // starts a new redactor: the first pass of a log's generations
}

// passes orders the selected files for scanning: each log's previous
// generation (<name>.1) comes right before it and shares its redactor, so
// a private key block that rotated mid-block stays hidden; that .1 is read
// to carry the state even when only the current file is selected.
func (d *Dir) passes(selected []File) ([]pass, error) {
	all, err := d.List()
	if err != nil {
		return nil, err
	}
	listed := map[string]File{}
	for _, f := range all {
		listed[f.Name] = f
	}
	chosen := map[string]bool{}
	for _, f := range selected {
		chosen[f.Name] = true
	}
	var ps []pass
	done := map[string]bool{}
	for _, f := range selected {
		cur := f
		if base, ok := strings.CutSuffix(f.Name, RotatedSuffix); ok && chosen[base] {
			cur = listed[base] // scanned with its current file, below
		}
		if done[cur.Name] {
			continue
		}
		done[cur.Name] = true
		if prev, ok := listed[cur.Name+RotatedSuffix]; ok && !strings.HasSuffix(cur.Name, RotatedSuffix) {
			done[prev.Name] = true
			ps = append(ps, pass{f: prev, emit: chosen[prev.Name], fresh: true}, pass{f: cur, emit: true})
			continue
		}
		ps = append(ps, pass{f: cur, emit: true, fresh: true})
	}
	return ps, nil
}

// selects reports whether q keeps a line of file f.
func (q Query) selects(f File, at time.Time, timed bool, handle string) bool {
	if !q.Since.IsZero() {
		if timed && at.Before(q.Since) || !timed && f.Modified.Before(q.Since) {
			return false
		}
	}
	if q.Handle != "" && f.Name != q.Handle+".log" && f.Name != q.Handle+".log"+RotatedSuffix && handle != q.Handle {
		return false
	}
	return true
}

// Show is the lines q selects in dir, oldest first, and how many matched
// before Tail cut them.
func (d *Dir) Show(q Query) ([]Line, int, error) {
	files, err := q.files(d)
	if err != nil {
		return nil, 0, err
	}
	ps, err := d.passes(files)
	if err != nil {
		return nil, 0, err
	}
	grep := strings.ToLower(q.Grep)
	keep := latest{n: q.Tail}
	var red out.LineRedactor
	matched := 0
	for rank, p := range ps {
		if p.fresh {
			red = out.LineRedactor{}
		}
		if !p.emit {
			if err := d.scan(p.f, &red, func(int, string, time.Time, bool, string, bool) {}); err != nil {
				return nil, 0, err
			}
			continue
		}
		f := p.f
		// Lines before the file's first time take that time once it is
		// known; with none, the file's modification time.
		lead := latest{n: q.Tail}
		var last time.Time
		err := d.scan(f, &red, func(n int, text string, at time.Time, timed bool, handle string, _ bool) {
			if timed {
				if last.IsZero() {
					for _, l := range lead.lines {
						l.order = at
						keep.add(l)
					}
					lead.lines = nil
				}
				last = at
			}
			if !q.selects(f, at, timed, handle) || grep != "" && !strings.Contains(strings.ToLower(text), grep) {
				return
			}
			matched++
			l := Line{File: f.Name, Line: n, Text: cut(text), order: last, rank: rank}
			if timed {
				t := at
				l.At = &t
			}
			if last.IsZero() {
				lead.add(l)
				return
			}
			keep.add(l)
		})
		if err != nil {
			return nil, 0, err
		}
		for _, l := range lead.lines {
			l.order = f.Modified
			keep.add(l)
		}
	}
	return keep.result(), matched, nil
}

// latest keeps the last n lines (all when n is 0) by the order Show prints
// them in: time, then the file's place (a .1 before its current file), then
// line number.
type latest struct {
	n     int
	lines []Line
}

func (k *latest) add(l Line) {
	k.lines = append(k.lines, l)
	if k.n > 0 && len(k.lines) > 2*k.n {
		k.trim()
	}
}

func (k *latest) trim() {
	slices.SortStableFunc(k.lines, func(a, b Line) int {
		return cmp.Or(a.order.Compare(b.order), cmp.Compare(a.rank, b.rank), cmp.Compare(a.Line, b.Line))
	})
	if k.n > 0 && len(k.lines) > k.n {
		k.lines = append(k.lines[:0], k.lines[len(k.lines)-k.n:]...)
	}
}

func (k *latest) result() []Line {
	k.trim()
	if k.lines == nil {
		return []Line{}
	}
	return k.lines
}

// cut is s, cut at MaxLine bytes on a rune boundary with a marker, its
// control characters made visible.
func cut(s string) string {
	if len(s) <= MaxLine {
		return out.Visible(s)
	}
	n := MaxLine
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return out.Visible(s[:n]) + "… [cut: " + strconv.Itoa(len(s)) + " bytes]"
}
