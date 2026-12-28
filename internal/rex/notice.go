package rex

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A notice that leads to a pane when the user clicks it is one the pane's own
// terminal asks for: Rex for Mac shows a program's OSC 777 as a notification,
// and a click on it brings Rex to the front at that program's tab. No method
// of Rex's API asks for one, so Notify writes the sequence to the terminal's
// device beside the program that runs there.

// ErrNoNotice: Rex got no notice, so it is still to be shown.
var ErrNoNotice = errors.New("no notice from this pane")

//go:embed notice.lua
var noticeScript string

// noticeMax bounds the sequence of a notice, in bytes. A terminal's queue
// takes 1024 at once from a writer that does not wait; of a longer one it
// would take the head, and what the program draws next would be read as the
// rest of the notice.
const noticeMax = 1000

// noticeTitleMax bounds its title.
const noticeTitleMax = 200

// Notify has block's terminal ask for a desktop notice of title and text, and
// returns nil once Rex took it. Its error is an ErrNoNotice: Rex for Mac is not
// connected to the block's session from this machine, or its setting Terminal
// notifications is off; the block is gone, detached, or on another host; the
// program there did not stop drawing before ctx ended; or Rex did not read what
// was written. It may outlive ctx by CancelGrace.
func (c Client) Notify(ctx context.Context, block, title, text string) error {
	// The terminal is found by the pid its server tells, so on this machine.
	if server := cmp.Or(c.Server, os.Getenv("REX_SERVER")); server != "" && !strings.HasPrefix(server, "unix://") {
		return fmt.Errorf("%w: %s is not a server of this machine", ErrNoNotice, server)
	}
	off := make(chan bool, 1)
	go func() { off <- terminalNoticesOff(ctx) }()
	pid, err := c.noticePane(ctx, block)
	if err == nil && <-off {
		err = errors.New("Rex's setting Terminal notifications is off")
	}
	if err == nil {
		err = writeToTerminalOf(ctx, pid, noticeSequence(title, text))
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoNotice, err)
	}
	return nil
}

// noticePane is the process of block whose terminal can show a notice.
func (c Client) noticePane(ctx context.Context, block string) (pid int, err error) {
	args, err := json.Marshal(map[string]string{"block": block})
	if err != nil {
		return 0, err
	}
	out, err := c.run(ctx, []byte(noticeScript), "do", "-s", block, "-", "--args", string(args))
	if err != nil {
		return 0, err
	}
	return decodeNoticePane(block, out)
}

func decodeNoticePane(block string, out []byte) (pid int, err error) {
	var res struct {
		Host  string `json:"host"`
		Block *struct {
			WindowID string `json:"window_id"`
			HostID   string `json:"host_id"`
		} `json:"block"`
		Clients luaList[struct {
			State string `json:"connection_state"`
			Info  struct {
				Kind     string `json:"kind"`
				Platform string `json:"platform"`
			} `json:"info"`
			Principal struct {
				Transport string `json:"transport"`
			} `json:"principal"`
		}] `json:"clients"`
		Process struct {
			Child *Process `json:"child"`
		} `json:"process"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return 0, fmt.Errorf("decode the pane of a notice: %w", err)
	}
	switch b := res.Block; {
	case b == nil:
		return 0, fmt.Errorf("%w: %s", ErrNotFound, block)
	case b.WindowID == "":
		return 0, fmt.Errorf("%s is in no tab", block)
	case b.HostID != res.Host:
		return 0, fmt.Errorf("%s is on another host", block)
	case res.Process.Child == nil || res.Process.Child.PID <= 0:
		return 0, fmt.Errorf("nothing runs in %s", block)
	}
	for _, cl := range res.Clients {
		// An app on another machine connects over a network transport.
		if cl.State == "connected" && cl.Info.Kind == "app" && cl.Info.Platform == "macos" && cl.Principal.Transport == "unix" {
			return res.Process.Child.PID, nil
		}
	}
	return 0, errors.New("Rex for Mac is not connected to its session")
}

// noticeSequence is the OSC 777 that asks for a notice. Title and text are
// others' words: no control character of theirs, so no end of the sequence,
// gets into it, and no semicolon of the title is read as the one before the
// text. Words too long for noticeMax are cut.
func noticeSequence(title, text string) []byte {
	const head, end = "\x1b]777;notify;", "\x1b\\"
	title = cut(strings.ReplaceAll(harmless(title), ";", ","), noticeTitleMax)
	text = cut(harmless(text), noticeMax-len(head)-len(title)-len(";")-len(end))
	return []byte(head + title + ";" + text + end)
}

// harmless is s with a space for each control character (C0, DEL, C1) and
// line separator, and U+FFFD for what is not UTF-8.
func harmless(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, string(utf8.RuneError)))
}

// cut is s in at most limit bytes, ending in an ellipsis when it is longer.
func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const more = "…"
	n := limit - len(more)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + more
}
