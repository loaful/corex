package rex

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// stubRex is a rex that runs script in its place.
func stubRex(t *testing.T, script string) Client {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "rex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return Client{Bin: bin, Server: "unix:///s"}
}

func TestFollowStatusTellsEachReportInOrder(t *testing.T) {
	c := stubRex(t, `echo
echo block:a blocked 2026-12-27T22:51:46.518595-08:00
echo
echo block:b working 2026-12-28T06:51:47Z
`)
	var got []string
	err := c.FollowStatus(context.Background(), "session:s", func(r StatusReport) {
		got = append(got, r.Block+" "+r.State+" "+r.At.UTC().Format(time.RFC3339Nano))
	})
	want := []string{"block:a blocked 2026-12-28T06:51:46.518595Z", "block:b working 2026-12-28T06:51:47Z"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%q %v, want %q", got, err, want)
	}
}

// beats is a follower with nothing to report: like the real one, it ends once
// nobody reads it, also when this test is killed.
const beats = "while echo; do sleep 1; done\n"

func TestFollowStatusEnds(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		cancel bool
		want   string // in its error; "" for none
	}{
		"with its caller":             {beats, true, ""},
		"with the server":             {"echo gone >&2; exit 4\n", false, "gone"},
		"at a line that is no report": {"echo what\n" + beats, false, "no report"},
		"at a time that is none":      {"echo block:a blocked noon\n" + beats, false, "no report"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if c.cancel {
				time.AfterFunc(200*time.Millisecond, cancel)
			}
			start := time.Now()
			err := stubRex(t, c.script).FollowStatus(ctx, "session:s", func(StatusReport) {})
			if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("it took %s", d)
			}
		})
	}
}
