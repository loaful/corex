package logs

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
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

// List is every regular file directly in dir, by name; symlinks,
// directories, and other special files are skipped. A missing dir is an
// empty list; a dir that is a symlink or not a directory is refused.
func List(dir string) ([]File, error) {
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []File{}, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fault.New(fault.FailedPrecondition, "%s is not a directory (a symlink is not followed)", dir).
			With("reason", "logs_not_a_directory").With("path", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := []File{}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue // gone or replaced since the read
		}
		f := classify(e.Name())
		f.Size, f.Modified = info.Size(), info.ModTime().UTC()
		files = append(files, f)
	}
	return files, nil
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

// files resolves q.Names against the listing: each a bare name of a listed
// file, or every listed file when none is named.
func (q Query) files(dir string) ([]File, error) {
	all, err := List(dir)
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
func scan(dir string, f File, each func(n int, redacted string, at time.Time, timed bool, handle string, newline bool)) error {
	fd, err := os.OpenFile(filepath.Join(dir, f.Name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return nil // rotated away or replaced by a symlink since the listing
	}
	if err != nil {
		return err
	}
	defer fd.Close()
	if st, err := fd.Stat(); err != nil || !st.Mode().IsRegular() {
		return err
	}
	br := bufio.NewReaderSize(fd, 64<<10)
	var red out.LineRedactor
	for n := 1; ; n++ {
		raw, err := br.ReadString('\n')
		if len(raw) > 0 {
			line, newline := strings.CutSuffix(raw, "\n")
			at, handle, timed := lineMeta(line)
			if timed {
				// A line with a time of its own is a new entry, never a
				// key block's body: a block cut short inside an earlier
				// entry ends there.
				red = out.LineRedactor{}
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
func Show(dir string, q Query) ([]Line, int, error) {
	files, err := q.files(dir)
	if err != nil {
		return nil, 0, err
	}
	grep := strings.ToLower(q.Grep)
	var lines []Line
	matched := 0
	for rank, f := range files {
		var kept []Line // the file's last Tail matches
		var last, first time.Time
		err := scan(dir, f, func(n int, red string, at time.Time, timed bool, handle string, _ bool) {
			if timed {
				last = at
				if first.IsZero() {
					first = at
				}
			}
			if !q.selects(f, at, timed, handle) || grep != "" && !strings.Contains(strings.ToLower(red), grep) {
				return
			}
			matched++
			l := Line{File: f.Name, Line: n, Text: cut(red), order: last, rank: rank}
			if timed {
				t := at
				l.At = &t
			}
			kept = append(kept, l)
			if q.Tail > 0 && len(kept) > 2*q.Tail {
				kept = append(kept[:0], kept[len(kept)-q.Tail:]...)
			}
		})
		if err != nil {
			return nil, 0, err
		}
		if q.Tail > 0 && len(kept) > q.Tail {
			kept = kept[len(kept)-q.Tail:]
		}
		// Lines before the file's first time take that time; a file with
		// no time at all orders by its modification.
		if first.IsZero() {
			first = f.Modified
		}
		for i := range kept {
			if kept[i].order.IsZero() {
				kept[i].order = first
			}
		}
		lines = append(lines, kept...)
	}
	slices.SortStableFunc(lines, func(a, b Line) int {
		return cmp.Or(a.order.Compare(b.order), cmp.Compare(a.rank, b.rank), cmp.Compare(a.Line, b.Line))
	})
	if q.Tail > 0 && len(lines) > q.Tail {
		lines = lines[len(lines)-q.Tail:]
	}
	if lines == nil {
		lines = []Line{}
	}
	return lines, matched, nil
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
