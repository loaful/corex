package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// admitOutcome is what an arrival gate did with claude-02's unread mail,
// named by subject: what it kept (with the priority it reported) and why it
// quarantined the rest.
func admitOutcome(t *testing.T, e Env) []string {
	t.Helper()
	kept, err := e.admitMail(context.Background(), recordNamed(t, e, "claude-02"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range kept {
		h, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, m.id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("kept %s priority=%s passive=%v verdict=%v", h.Subject, m.priority, m.passive, m.verdict.Committed))
	}
	for _, reason := range quarantined(t, e, "claude-02") {
		out = append(out, "quarantined "+reason)
	}
	slices.Sort(out)
	return out
}

func unreadIDs(t *testing.T, e Env) []string {
	t.Helper()
	ids, err := amq.Unread(e.Paths.Root(), "claude-02")
	if err != nil || len(ids) == 0 {
		t.Fatalf("unread %v %v", ids, err)
	}
	return ids
}

// rewritePriority replaces the priority in message id's header file:
// renamed over it when replace, else written in place.
func rewritePriority(t *testing.T, e Env, id, priority string, replace bool) {
	t.Helper()
	path := filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), id+".md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(b), `"priority": "normal"`, `"priority": "`+priority+`"`, 1)
	if changed == string(b) {
		t.Fatalf("no priority to change in %s", b)
	}
	if !replace {
		if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path+".tmp", []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func admitCacheFile(e Env) string {
	matches, _ := filepath.Glob(filepath.Join(e.Paths.Home, "cache", "admit", "*.json"))
	if len(matches) != 1 {
		return ""
	}
	return matches[0]
}

// Mail the gate admitted before is decided again at every gate from what it
// read, with the reader and links as they are then, and read again when its
// file or provenance changed: after any change the gate does what a gate
// with no cache does.
func TestAdmitCacheDecidesAsTheFilesDoAfterAnyChange(t *testing.T) {
	cases := map[string]func(t *testing.T, e Env){
		"nothing changed": func(t *testing.T, e Env) {},
		"the reader left the session and came back": func(t *testing.T, e Env) {
			for _, session := range []string{"session:b", "session:a"} {
				if err := e.Store.Moved("claude-02", session, "window:X", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
		},
		"the reader moved to another Epic": func(t *testing.T, e Env) {
			if err := e.Store.Moved("claude-02", "session:b", "window:X", time.Now()); err != nil {
				t.Fatal(err)
			}
		},
		"a message file was replaced": func(t *testing.T, e Env) {
			id := unreadIDs(t, e)[0]
			path := filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), id+".md")
			h, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, id)
			if err != nil {
				t.Fatal(err)
			}
			h.Priority, h.Notify = "urgent", "passive"
			b, _ := json.Marshal(h)
			tmp := path + ".tmp"
			if err := os.WriteFile(tmp, []byte("---json\n"+string(b)+"\n---\nreplaced\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, path); err != nil {
				t.Fatal(err)
			}
		},
		"a message file was rewritten in place": func(t *testing.T, e Env) {
			rewritePriority(t, e, unreadIDs(t, e)[1], "low", false)
		},
		"a provenance record was rewritten": func(t *testing.T, e Env) {
			id := unreadIDs(t, e)[2]
			p, ok, err := e.Store.CommittedProvenance(id)
			if err != nil || !ok {
				t.Fatalf("provenance %v %v", ok, err)
			}
			p.From.SessionID, p.Token = "session:elsewhere", ""
			if err := e.Store.CommitProvenance(p); err != nil {
				t.Fatal(err)
			}
		},
		"the cache is damaged": func(t *testing.T, e Env) {
			if err := os.WriteFile(admitCacheFile(e), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"the cache is of another schema": func(t *testing.T, e Env) {
			if err := os.WriteFile(admitCacheFile(e), []byte(`{"schema":99,"entries":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			outcome := func(cached bool) []string {
				e, _ := unreadWorld(t, 4)
				admitOutcome(t, e) // judged, and cached
				if admitCacheFile(e) == "" {
					t.Fatal("no admission cache after the first gate")
				}
				admitOutcome(t, e) // through the cache
				change(t, e)
				if !cached {
					if err := os.RemoveAll(filepath.Join(e.Paths.Home, "cache", "admit")); err != nil {
						t.Fatal(err)
					}
				}
				return admitOutcome(t, e)
			}
			warm, cold := outcome(true), outcome(false)
			if !slices.Equal(warm, cold) {
				t.Fatalf("with the cache:\n%s\nwithout:\n%s", strings.Join(warm, "\n"), strings.Join(cold, "\n"))
			}
		})
	}
}

// The fence and the replaced file are seen through the cache: the moved
// reader's mail is quarantined as fenced, and a replaced file's header is
// read again.
func TestAdmitCacheSeesAMoveAndAReplacedFile(t *testing.T) {
	e, _ := unreadWorld(t, 2)
	admitOutcome(t, e)
	id := unreadIDs(t, e)[0]
	rewritePriority(t, e, id, "urgent", true)
	subject := func(id string) string {
		h, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, id)
		if err != nil {
			t.Fatal(err)
		}
		return h.Subject
	}
	other := map[string]string{"task 0": "task 1", "task 1": "task 0"}[subject(id)]
	got := admitOutcome(t, e)
	want := []string{"kept " + subject(id) + " priority=urgent passive=false verdict=true", "kept " + other + " priority=normal passive=false verdict=true"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("after a replaced file: %q", got)
	}
	for _, session := range []string{"session:b", "session:a"} {
		if err := e.Store.Moved("claude-02", session, "window:X", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if got := admitOutcome(t, e); !slices.Equal(got, []string{"quarantined " + core.ReasonFenced, "quarantined " + core.ReasonFenced}) {
		t.Fatalf("after a move: %q", got)
	}
	if f := admitCacheFile(e); f != "" {
		t.Fatalf("a cache of quarantined mail: %s", f)
	}
}

// A gate whose mail is all cached writes nothing; one that drains mail
// drops it from the cache, and the last drain removes it.
func TestAdmitCacheIsWrittenOnlyWhenItChanges(t *testing.T) {
	e, _ := unreadWorld(t, 3)
	admitOutcome(t, e)
	path := admitCacheFile(e)
	before, err := fsutil.StatKey(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	admitOutcome(t, e)
	admitOutcome(t, e)
	if after, err := fsutil.StatKey(path); err != nil || after != before {
		t.Fatalf("a steady gate rewrote its cache: %+v -> %+v %v", before, after, err)
	}
	ids := unreadIDs(t, e)
	drain := func(id string) {
		t.Helper()
		inbox := amq.Inbox(e.Paths.Root(), "claude-02")
		cur := filepath.Join(filepath.Dir(inbox), "cur")
		if err := os.MkdirAll(cur, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(inbox, id+".md"), filepath.Join(cur, id+".md")); err != nil {
			t.Fatal(err)
		}
	}
	drain(ids[0])
	if got := admitOutcome(t, e); len(got) != 2 {
		t.Fatalf("after a drain: %q", got)
	}
	if c := e.Store.AdmitCache("claude-02"); len(c) != 2 {
		t.Fatalf("the cache holds %d entries after a drain", len(c))
	}
	drain(ids[1])
	drain(ids[2])
	if _, err := e.admitMail(context.Background(), recordNamed(t, e, "claude-02")); err != nil {
		t.Fatal(err)
	}
	if f := admitCacheFile(e); f != "" {
		t.Fatalf("a cache with no unread mail: %s", f)
	}
}

// A gate over mail it admitted before reads neither its files nor its
// provenance again: it allocates a fraction of what a gate with no cache
// does.
func TestAdmitMailDoesNotReadAdmittedMailAgain(t *testing.T) {
	e, rec := unreadWorld(t, 50)
	ctx := context.Background()
	gate := func() {
		if kept, err := e.admitMail(ctx, rec); err != nil || len(kept) != 50 {
			t.Fatalf("kept %d, %v", len(kept), err)
		}
	}
	gate()
	cacheDir := filepath.Join(e.Paths.Home, "cache", "admit")
	cold := testing.AllocsPerRun(10, func() {
		if err := os.RemoveAll(cacheDir); err != nil {
			t.Fatal(err)
		}
		gate()
	})
	gate()
	warm := testing.AllocsPerRun(10, gate)
	if warm > cold*0.6 {
		t.Fatalf("a gate over cached mail allocates %.0f times, one with no cache %.0f", warm, cold)
	}
}
