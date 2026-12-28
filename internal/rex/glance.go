package rex

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// GlanceReadFor is how long one read of a Glance waits for its answer, and
// so what one silent pane can cost a look.
const GlanceReadFor = 2 * time.Second

// ErrSilent: the server answers, but this pane's read got no answer in
// GlanceReadFor.
var ErrSilent = errors.New("the pane did not answer")

//go:embed glance.lua
var glanceScript string

// Glance is one look at a session, read in one rex process: its layout, and
// what the asked blocks showed. It is what a watcher observes; a check made
// right before acting on a pane reads that pane anew.
type Glance struct {
	// Blocks is the session's layout, detached blocks included.
	Blocks []Block
	// Session is the session's label and windows; Read is false when Rex
	// could not describe it.
	Session Seen[Session]
	// Instance is the server's instance id, read with the programs.
	Instance Seen[string]
	// Panes holds each asked block's reads.
	Panes map[string]PaneGlance
}

// PaneGlance is what one block showed. The reads its Glance did not ask for
// are zero.
type PaneGlance struct {
	Foreground Seen[*Process] // nil: the terminal reports none
	Title      Seen[string]
	Status     Seen[*Status] // nil: no root record
	Size       Seen[Size]
	Screen     Seen[string] // as CaptureVT
}

// SilentPane is a pane that gave no answer, for the reason err: each read of
// it is as silent.
func SilentPane(err error) PaneGlance {
	return PaneGlance{
		Foreground: Seen[*Process]{Err: err},
		Title:      Seen[string]{Err: err},
		Status:     Seen[*Status]{Err: err},
		Size:       Seen[Size]{Err: err},
		Screen:     Seen[string]{Err: err},
	}
}

// Silence is why the pane gave no answer to one of its reads, nil when it
// answered each.
func (p PaneGlance) Silence() error {
	return cmp.Or(p.Foreground.Err, p.Title.Err, p.Status.Err, p.Size.Err, p.Screen.Err)
}

// Seen is one read of a Glance: its Value once Read; Err, an ErrSilent, when
// the pane gave no answer; and neither when the Glance cannot say, because it
// did not ask or the server refused. A refusal says nothing about the block:
// a Glance sees one session, so a block moved to another one is refused just
// as a closed one is, and a screen past the server's response limit is too.
// Only a read of that block alone tells.
type Seen[T any] struct {
	Value T
	Read  bool
	Err   error
}

// GlanceReads chooses what a Glance reads of each block.
type GlanceReads int

const (
	// GlancePrograms reads what runs in a pane: its foreground process and
	// title, with the server's instance.
	GlancePrograms GlanceReads = iota
	// GlanceScreens reads what a pane shows: its program status, size, and
	// screen.
	GlanceScreens
)

var glanceMethods = map[GlanceReads][]string{
	GlancePrograms: {"process", "title"},
	GlanceScreens:  {"program_status", "size", "format"},
}

// Glance reads session's layout and reads of each of blocks. It fails as a
// whole only when the session is gone (ErrNotFound), the server is
// (ErrUnreachable, also when it goes away or stalls on the way), or ctx
// ends; a pane that cannot be read fails alone (Seen).
func (c Client) Glance(ctx context.Context, session string, blocks []string, reads GlanceReads) (Glance, error) {
	args, err := json.Marshal(map[string]any{"blocks": blocks, "reads": glanceMethods[reads], "server": reads == GlancePrograms})
	if err != nil {
		return Glance{}, err
	}
	out, err := c.run(ctx, []byte(glanceScript), "--timeout", GlanceReadFor.String(), "do", "-s", session, "-", "--args", string(args))
	if ctx.Err() != nil {
		// A killed rex exits without a word: ctx says why.
		return Glance{}, fmt.Errorf("rex glance at %s: %w", session, ctx.Err())
	}
	if err != nil {
		return Glance{}, err
	}
	return decodeGlance(session, out)
}

// luaList is a JSON array a Lua script returned: an empty table has no kind
// of its own, so an empty list arrives as {}.
type luaList[T any] []T

func (l *luaList[T]) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("{}")) {
		*l = nil
		return nil
	}
	return json.Unmarshal(b, (*[]T)(l))
}

type glanceRead struct {
	V      json.RawMessage `json:"v"`
	Silent string          `json:"silent"`
}

func decodeGlance(session string, out []byte) (Glance, error) {
	var res struct {
		Blocks luaList[Block] `json:"blocks"`
		View   *struct {
			ID      string          `json:"session_id"`
			Label   string          `json:"label"`
			Windows luaList[Window] `json:"windows"`
		} `json:"view"`
		Server struct {
			InstanceID string `json:"instance_id"`
		} `json:"server"`
		Panes luaList[struct {
			ID    string                `json:"id"`
			Reads map[string]glanceRead `json:"reads"`
		}] `json:"panes"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return Glance{}, fmt.Errorf("decode the glance at %s: %w", session, err)
	}
	g := Glance{Blocks: res.Blocks, Panes: make(map[string]PaneGlance, len(res.Panes))}
	for i := range g.Blocks {
		g.Blocks[i].SessionID = session
	}
	if v := res.View; v != nil {
		g.Session = Seen[Session]{Value: Session{ID: v.ID, Label: v.Label, Windows: v.Windows}, Read: true}
	}
	if id := res.Server.InstanceID; id != "" {
		g.Instance = Seen[string]{Value: id, Read: true}
	}
	for _, p := range res.Panes {
		g.Panes[p.ID] = PaneGlance{
			Foreground: seen(p.Reads["process"], decodeForeground),
			Title:      seen(p.Reads["title"], decodeTitle),
			Status:     seen(p.Reads["program_status"], decodeStatus),
			Size:       seen(p.Reads["size"], decodeAs[Size]),
			Screen:     seen(p.Reads["format"], decodeScreen),
		}
	}
	return g, nil
}

// seen decodes one read. A result that does not decode is one the Glance
// cannot say anything about: the read of that block alone reports it.
func seen[T any](r glanceRead, decode func(json.RawMessage) (T, error)) Seen[T] {
	if r.Silent != "" {
		return Seen[T]{Err: fmt.Errorf("%w: %s", ErrSilent, r.Silent)}
	}
	if len(r.V) == 0 {
		return Seen[T]{}
	}
	v, err := decode(r.V)
	return Seen[T]{Value: v, Read: err == nil}
}

func decodeAs[T any](b json.RawMessage) (v T, err error) {
	err = json.Unmarshal(b, &v)
	return v, err
}

// decodeForeground is the foreground process in a process result, nil when
// the terminal reports none.
func decodeForeground(b json.RawMessage) (*Process, error) {
	res, err := decodeAs[struct {
		Foreground *Process `json:"foreground"`
	}](b)
	return res.Foreground, err
}

func decodeTitle(b json.RawMessage) (string, error) {
	res, err := decodeAs[struct {
		Title string `json:"title"`
	}](b)
	return res.Title, err
}

// decodeStatus is the root record in a program_status result, with what the
// others say runs, nil when there is none.
func decodeStatus(b json.RawMessage) (*Status, error) {
	res, err := decodeAs[struct {
		Records luaList[struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Status
		}] `json:"records"`
	}](b)
	if err != nil {
		return nil, err
	}
	var root *Status
	var running []string
	for _, r := range res.Records {
		switch {
		case r.ID == "":
			if root == nil {
				root = &r.Status
			}
		case r.State == "working" && r.Title != "":
			running = append(running, r.Title)
		}
	}
	if root != nil {
		root.Running = running
	}
	return root, nil
}

// decodeScreen is the screen in a format result, ending in a newline as
// `rex capture` prints it.
func decodeScreen(b json.RawMessage) (string, error) {
	res, err := decodeAs[struct {
		Content *string `json:"content"`
	}](b)
	if err != nil {
		return "", err
	}
	if res.Content == nil {
		return "", errors.New("no content")
	}
	if strings.HasSuffix(*res.Content, "\n") {
		return *res.Content, nil
	}
	return *res.Content + "\n", nil
}
