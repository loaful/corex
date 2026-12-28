package rex

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// Others' words cannot end a notice's sequence, start another, or move the
// semicolon between title and text, and a long one is cut to what a terminal
// takes at once.
func TestANoticeSequenceHoldsOnlyWords(t *testing.T) {
	for _, c := range []struct{ name, title, text, want string }{
		{"plain", "corex", "lead waits on you", "corex;lead waits on you"},
		{"semicolons", "a;b", "c;d;;e", "a,b;c;d;;e"},
		{"the end of the sequence", "a\x1b\\b", "c\x07d\x1b]0;x\x07e", "a \\b;c d ]0;x e"},
		{"C1 controls", "a\u009cb", "c\u009b2Jd\u0090e", "a b;c 2Jd e"},
		{"bytes that are no UTF-8", "a\x9cb", "c\x9b\x9dd", "a\ufffdb;c\ufffdd"},
		{"lines", "a\nb", "c\r\nd\te\u2028f\x7fg", "a b;c  d e f g"},
		{"every script", "修　复", "日本語の本 👩\u200d💻 é", "修　复;日本語の本 👩\u200d💻 é"},
	} {
		if got, want := string(noticeSequence(c.title, c.text)), "\x1b]777;notify;"+c.want+"\x1b\\"; got != want {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}
	for _, unit := range []string{"x", "é", "本", "👩\u200d💻"} {
		long := strings.Repeat(unit, 3000)
		got := string(noticeSequence(long, long))
		if len(got) > noticeMax || len(got) < noticeMax-8 || !utf8.ValidString(got) || !strings.HasSuffix(got, "…\x1b\\") || strings.Count(got, "…;") != 1 {
			t.Errorf("a long notice of %q: %d bytes, %q", unit, len(got), got)
		}
	}
}

// Which panes a notice can come from, by what Rex says of them.
func TestThePaneOfANoticeIsOneRexForMacShows(t *testing.T) {
	const (
		block = `"block":{"block_id":"block:a","window_id":"window:1","host_id":"h"}`
		app   = `{"connection_state":"connected","info":{"kind":"app","platform":"macos"},"principal":{"transport":"unix"}}`
		cli   = `{"connection_state":"connected","info":{"kind":"cli","platform":"macos"},"principal":{"transport":"unix"}}`
		runs  = `"process":{"child":{"pid":42,"name":"claude"}}`
	)
	for _, c := range []struct {
		name, out string
		pid       int
		is        error
	}{
		{name: "a pane the app shows", out: `{"host":"h",` + block + `,"clients":[` + cli + `,` + app + `],` + runs + `}`, pid: 42},
		{name: "a block that is gone", out: `{}`, is: ErrNotFound},
		{name: "a detached block", out: `{"host":"h","block":{"block_id":"block:a","host_id":"h"},"clients":[` + app + `],` + runs + `}`},
		{name: "a block on another host", out: `{"host":"h2",` + block + `,"clients":[` + app + `],` + runs + `}`},
		{name: "no app", out: `{"host":"h",` + block + `,"clients":[` + cli + `],` + runs + `}`},
		{name: "no client", out: `{"host":"h",` + block + `,"clients":{},` + runs + `}`},
		{name: "an app that left", out: `{"host":"h",` + block + `,"clients":[` + strings.Replace(app, "connected", "lost", 1) + `],` + runs + `}`},
		{name: "an app on another machine", out: `{"host":"h",` + block + `,"clients":[` + strings.Replace(app, "unix", "tailscale", 1) + `],` + runs + `}`},
		{name: "an iPhone", out: `{"host":"h",` + block + `,"clients":[` + strings.Replace(app, "macos", "ios", 1) + `],` + runs + `}`},
		{name: "a program that ended", out: `{"host":"h",` + block + `,"clients":[` + app + `],"process":{"last_exit":{"code":0}}}`},
	} {
		pid, err := decodeNoticePane("block:a", []byte(c.out))
		if pid != c.pid || (err == nil) != (c.pid != 0) || c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s: %d %v", c.name, pid, err)
		}
	}
}
