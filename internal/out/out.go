// Package out is the only writer of the process's stdout. Every public
// command's result leaves through Printer.Emit as one v:2 envelope (machine
// mode) or as text for a person (human mode); a stream's frames through
// Printer.Frames; and the four internal callbacks' protocol bytes through
// HookReply, PaneTitle, InjectProgress, and WatchFailed. TestStdoutSingleWriter
// fails the build of any other package that writes stdout.
package out

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/loaful/corex/internal/fault"
)

// Version is the envelope's "v".
const Version = 2

// Streams is the process's stdio as the CLI uses it.
type Streams struct {
	Stdout, Stderr io.Writer
	// StdoutTTY is a real isatty(stdout): /dev/null and pipes are not.
	StdoutTTY bool
}

// OS is the process's own stdio: the one place os.Stdout is named.
func OS() Streams {
	return Streams{Stdout: os.Stdout, Stderr: os.Stderr, StdoutTTY: isTerminal(os.Stdout.Fd())}
}

// Mode is how a command's result is printed.
type Mode int

const (
	// Machine prints exactly one JSON envelope line on stdout and nothing on
	// stderr, failures and panics included.
	Machine Mode = iota
	// Human prints data on stdout and diagnostics on stderr, without color.
	Human
)

// SelectMode picks the mode: --json is machine; --text, or a terminal on
// stdout without --json, is human; anything else (a pipe, a file,
// /dev/null) is machine.
func SelectMode(asJSON, asText, stdoutTTY bool) Mode {
	switch {
	case asJSON:
		return Machine
	case asText, stdoutTTY:
		return Human
	}
	return Machine
}

// Meta is the envelope's meta object.
type Meta struct {
	Verb     string `json:"verb"`
	TraceID  string `json:"trace_id,omitempty"`
	Complete *bool  `json:"complete,omitempty"`
}

type envelope struct {
	OK       bool         `json:"ok"`
	V        int          `json:"v"`
	Data     any          `json:"data"`
	Error    *fault.Error `json:"error,omitempty"`
	Meta     Meta         `json:"meta"`
	Warnings []string     `json:"warnings"`
}

// Response is one command's outcome. Err with Data set is a partial result
// (exit 7): the envelope says ok:false and still carries the data.
type Response struct {
	Data     any
	Err      *fault.Error
	Warnings []string
	// Incomplete marks a non-atomic batch (meta.complete=false): one some
	// of whose items failed, or one whose items each landed on their own,
	// so data reports each.
	Incomplete bool
	// Human renders Data for a person; nil uses the generic text renderer.
	Human func(w io.Writer) error
	// FieldOrder, when non-empty, sets the column or key order for the generic
	// text renderer (used when --fields is passed in human mode).
	FieldOrder []string
	// CellWidth, when non-zero, cuts each cell of the generic text table to
	// that many runes, ending in "…", so one long free-text value cannot
	// push the other columns off the screen. The JSON keeps every value.
	CellWidth int
}

// Printer prints the results of one invocation.
type Printer struct {
	Streams
	Mode    Mode
	Verb    string
	TraceID string
}

// TraceID is the caller's trace id, from the environment only.
func TraceID(getenv func(string) string) string {
	if v := getenv("COREX_TRACE_ID"); v != "" {
		return v
	}
	return getenv("AGENT_TRACE_ID")
}

// Emit prints r and returns the process exit status.
func (p Printer) Emit(r Response) int {
	code := 0
	if r.Err != nil {
		code = r.Err.Exit()
	}
	if p.Mode == Machine {
		warnings := r.Warnings
		if warnings == nil {
			warnings = []string{}
		}
		meta := Meta{Verb: p.Verb, TraceID: p.TraceID}
		if r.Incomplete {
			f := false
			meta.Complete = &f
		}
		env := envelope{OK: r.Err == nil, V: Version, Data: r.Data, Error: r.Err, Meta: meta, Warnings: warnings}
		b, err := marshalLine(env)
		if err != nil {
			b, _ = marshalLine(envelope{V: Version, Error: fault.New(fault.Internal, "encode the result: %v", err), Meta: meta, Warnings: warnings})
			code = 1
		}
		_, _ = p.Stdout.Write(b)
		return code
	}
	if r.Data != nil {
		if r.Human != nil {
			if err := r.Human(p.Stdout); err != nil {
				p.diag("print: %v", err)
			}
		} else {
			if err := renderText(p.Stdout, r.Data, r.FieldOrder, r.CellWidth); err != nil {
				p.diag("print: %v", err)
			}
		}
	}
	for _, w := range r.Warnings {
		p.diag("warning: %s", w)
	}
	if r.Err != nil {
		p.diag("%s", r.Err.Message)
		p.errorDetails(r.Err.Details)
		if r.Err.Hint != "" {
			p.diag("hint: %s", r.Err.Hint)
		}
		if r.Err.NextAction != "" {
			p.diag("next: %s", r.Err.NextAction)
		}
	}
	return code
}

// errorDetails prints an error's details for a person, one "key: value"
// line each in key order, after the message: a refusal's reason, a
// conflict's candidates. A value that is an object, or a list holding one,
// is left to --json; so is "for", which says whom the hint addresses.
func (p Printer) errorDetails(details map[string]any) {
	if len(details) == 0 {
		return
	}
	val, err := decodeOrdered(details)
	m, ok := val.(*orderedMap)
	if err != nil || !ok {
		return
	}
	for _, k := range m.keys {
		v := m.vals[k]
		if k == "for" || v == nil || nested(v) {
			continue
		}
		if s := formatCell(v); s != "-" {
			p.diag("%s: %s", k, Redact(s))
		}
	}
}

// nested reports whether v is an object or a list holding one.
func nested(v any) bool {
	switch x := v.(type) {
	case *orderedMap:
		return true
	case []any:
		return slices.ContainsFunc(x, nested)
	}
	return false
}

// Fail prints err as the invocation's failure.
func (p Printer) Fail(err *fault.Error) int { return p.Emit(Response{Err: err}) }

// diag writes one human diagnostic line to stderr, its control characters
// made visible so mail text cannot drive the terminal.
func (p Printer) diag(format string, a ...any) {
	fmt.Fprintf(p.Stderr, "corex: %s\n", Visible(fmt.Sprintf(format, a...)))
}

// ProgressReporter is where a long wait reports to a person: one
// "corex: <line>" on stderr per call, made visible and kept to one line; nil
// in machine mode, whose stderr stays empty. It is safe for concurrent use
// (a council's seats wait in parallel).
func (p Printer) ProgressReporter() func(string) {
	if p.Mode != Human || p.Stderr == nil {
		return nil
	}
	var mu sync.Mutex
	return func(msg string) {
		msg = strings.Join(strings.Fields(msg), " ")
		if msg == "" {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		p.diag("%s", msg)
	}
}

// Frames is where a stream writes its NDJSON frames once connected.
func (p Printer) Frames() io.Writer { return p.Stdout }

// Raw writes a document command's markdown in human mode.
func (p Printer) Raw(markdown string) {
	if !strings.HasSuffix(markdown, "\n") {
		markdown += "\n"
	}
	_, _ = io.WriteString(p.Stdout, markdown)
}

// Warnings collects lines written to it as envelope warnings (machine mode),
// or forwards them to stderr (human mode). The adapter's Diagnostics goes
// here, so housekeeping never puts bytes on a machine caller's stderr.
type Warnings struct {
	p       Printer
	mu      sync.Mutex // a stream's Rex poll writes beside its emitter
	lines   []string
	part    string
	discard bool
}

// NewWarnings is a collector for p.
func NewWarnings(p Printer) *Warnings { return &Warnings{p: p} }

// Discard, in machine mode, drops the warnings collected so far and every
// later one: a stream calls it once its first frame is out, since no
// envelope will carry them, so a long stream holds none in memory. Human
// mode forwards each line to stderr as it comes and is unchanged.
func (w *Warnings) Discard() {
	if w.p.Mode != Machine {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.discard, w.lines, w.part = true, nil, ""
}

func (w *Warnings) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.discard {
		return len(b), nil
	}
	s := w.part + string(b)
	for {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			break
		}
		w.add(s[:i])
		s = s[i+1:]
	}
	w.part = s
	return len(b), nil
}

// Add records one warning.
func (w *Warnings) Add(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.add(line)
}

func (w *Warnings) add(line string) {
	if w.discard {
		return
	}
	if line = strings.TrimSpace(line); line == "" {
		return
	}
	if w.p.Mode == Human {
		w.p.diag("%s", line)
		return
	}
	w.lines = append(w.lines, line)
}

// Lines are the warnings collected so far (machine mode).
func (w *Warnings) Lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.part != "" {
		w.add(w.part)
		w.part = ""
	}
	return w.lines
}

func marshalLine(v any) ([]byte, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// HookReply writes a harness hook's reply, in that harness's own format.
func HookReply(s Streams, reply string) { _, _ = io.WriteString(s.Stdout, reply) }

// PaneTitle answers a harness that asks for its window title: one line.
func PaneTitle(s Streams, title string) { fmt.Fprintln(s.Stdout, title) }

// InjectProgress is amq wake's injector protocol: one AMQ_INJECT_PROGRESS
// line on stderr, and the reason on a second when there is one. stdout
// stays empty.
func InjectProgress(s Streams, progress, code, note string) {
	fmt.Fprintf(s.Stderr, "AMQ_INJECT_PROGRESS=%s\n", progress)
	if code != "" {
		fmt.Fprintf(s.Stderr, "corex: %s: %s\n", code, note)
	}
}

// WatchFailed reports a session watcher's failure: the watcher runs
// detached, so its stdout carries nothing.
func WatchFailed(s Streams, err error) {
	fmt.Fprintf(s.Stderr, "corex: %v\n", err)
}

// Visible is s with every C0/C1 control character but tab and newline, and
// every bidi control, shown as an escape, so printing it cannot move the
// cursor, color the terminal, or reorder text.
func Visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || bidi(r):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func bidi(r rune) bool { return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 }

var secretRe = regexp.MustCompile(`(?i)((?:token|secret|password|passwd|api[_-]?key|authorization|COREX_SUMMON)\s*[=:]\s*)("[^"]*"|\S+)`)

// Redact hides values that look like secrets (token=…, password: …) in s,
// for crash dumps.
func Redact(s string) string { return secretRe.ReplaceAllString(s, "${1}<redacted>") }
