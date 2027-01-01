package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// secrets planted in the test logs; none may leave corex.
var plantedSecrets = []string{"s3cret-kv", "tok-json-planted", "ghp_PLANTEDabcdefghijklmnop0123", "env-planted-pw", "MIIEplantedKEYbody", "bearer-planted-jwt"}

// plantLogs writes a logs directory of every shape under the state dir:
// JSON, time-led, and banner lines, a rotated generation, a symlink, a
// directory, a long line, control characters, and a secret of each kind.
func plantLogs(t *testing.T) string {
	t.Helper()
	state := os.Getenv("COREX_HOME")
	dir := filepath.Join(state, "logs")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string, mtime time.Time) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	write("watchdog.log", `{"at":"2026-12-18T10:00:00Z","orchestrator":"claude-01","handle":"codex-02","step":"blocked","detail":"token=s3cret-kv"}`+"\n"+
		`{"at":"2026-12-18T10:20:00Z","orchestrator":"claude-01","handle":"claude-03","step":"deferred","detail":"{\"token\":\"tok-json-planted\"}"}`+"\n", at.Add(20*time.Minute))
	write("watchdog.log.1", `{"at":"2026-12-18T09:00:00Z","handle":"codex-02","step":"old"}`+"\n", at.Add(-time.Hour))
	write("blocked.log", "2026-12-18T10:10:00Z since 2026-12-18T10:09:30Z: codex-02 (lead claude-01) permission | push ghp_PLANTEDabcdefghijklmnop0123 | \x1b[31mred\n", at.Add(10*time.Minute))
	write("codex-02.log", "\n=== 2026-12-18T10:05:00Z spawn handle=codex-02\nwake: DB_PASSWORD=env-planted-pw\n-----BEGIN RSA PRIVATE KEY-----\nMIIEplantedKEYbody\n-----END RSA PRIVATE KEY-----\nAuthorization: Bearer bearer-planted-jwt\n"+strings.Repeat("y", 5000)+"\n", at.Add(5*time.Minute))
	write("crash-20261218T080000.000000000Z.txt", "time: 2026-12-18T08:00:00Z\npanic: boom\n", at.Add(-2*time.Hour))
	write("watch-session_01a1eac4-f222-7d79-9291-9a8a86d39ec3.log", "watching\n", at.Add(-3*time.Hour))
	if err := os.Symlink(filepath.Join(state, "secret-elsewhere"), filepath.Join(dir, "link.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "secret-elsewhere"), []byte("through-the-symlink\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// treeStat is every path under root with its type, mode, size, mtime, and
// symlink target, so any write under it shows.
func treeStat(t *testing.T, root string) []string {
	t.Helper()
	var s []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) && p == root {
			s = append(s, "absent")
			return nil
		}
		if err != nil {
			return err
		}
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		target, _ := os.Readlink(p)
		s = append(s, fmt.Sprintf("%s %v %d %d %s", p, st.Mode(), st.Size(), st.ModTime().UnixNano(), target))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func logLines(t *testing.T, env envelope) []struct {
	File string     `json:"file"`
	Line int        `json:"line"`
	At   *time.Time `json:"at"`
	Text string     `json:"text"`
} {
	t.Helper()
	var d struct {
		Items []struct {
			File string     `json:"file"`
			Line int        `json:"line"`
			At   *time.Time `json:"at"`
			Text string     `json:"text"`
		} `json:"items"`
		Total     int  `json:"total"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(env.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Items
}

// logs list, show, and export write nothing under the state directory,
// with logs planted, with no logs directory, and with no state directory
// at all.
func TestLogsVerbsAreReadOnly(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	state := os.Getenv("COREX_HOME")
	outDir := filepath.Join(home, "bundles")
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	n := 0
	verbs := func() [][]string {
		n++
		return [][]string{
			{"logs", "list"},
			{"logs", "list", "--text"},
			{"logs", "show"},
			{"logs", "show", "--text", "--since", "1h", "--grep", "x", "--handle", "codex-02", "--tail", "1"},
			{"logs", "export", "--out", filepath.Join(outDir, fmt.Sprintf("dry-%d.tar.gz", n)), "--dry-run"},
			{"logs", "export", "--out", filepath.Join(outDir, fmt.Sprintf("b-%d.tar.gz", n))},
		}
	}
	for _, setup := range []struct {
		name string
		make func()
	}{
		{"no state directory", func() {}},
		{"no logs directory", func() {
			if err := os.MkdirAll(filepath.Join(state, "identities"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"planted logs", func() { plantLogs(t) }},
	} {
		setup.make()
		before := treeStat(t, state)
		for _, args := range verbs() {
			r := invoke(t, "", args...)
			if r.code != 0 {
				t.Errorf("%s: %q: exit %d\n%s%s", setup.name, args, r.code, r.stdout, r.stderr)
			}
		}
		if after := treeStat(t, state); !slices.Equal(before, after) {
			t.Errorf("%s: the state directory changed:\nbefore %q\nafter  %q", setup.name, before, after)
		}
	}
}

// logs list reports each regular file with its kind; symlinks and
// directories are skipped, and a rotated generation is "rotated".
func TestLogsList(t *testing.T) {
	isolate(t)
	stubTools(t)
	code, env := machine(t, "logs", "list")
	if code != 0 || string(env.Data) != `{"items":[],"total":0,"truncated":false}` {
		t.Fatalf("no logs: exit %d %s", code, env.Data)
	}
	plantLogs(t)
	code, env = machine(t, "logs", "list")
	var d struct {
		Items []struct {
			Name, Kind, Handle, Session string
			Size                        int64
			Modified                    time.Time
		}
		Total int
	}
	if err := json.Unmarshal(env.Data, &d); code != 0 || err != nil {
		t.Fatalf("exit %d: %v", code, err)
	}
	var got []string
	for _, it := range d.Items {
		got = append(got, it.Name+"="+it.Kind+":"+it.Handle+it.Session)
	}
	wantItems := []string{"blocked.log=blocked:", "codex-02.log=waker:codex-02", "crash-20261218T080000.000000000Z.txt=crash:",
		"watch-session_01a1eac4-f222-7d79-9291-9a8a86d39ec3.log=watch:session:01a1eac4-f222-7d79-9291-9a8a86d39ec3",
		"watchdog.log=watchdog:", "watchdog.log.1=rotated:"}
	if !slices.Equal(got, wantItems) || d.Total != len(wantItems) {
		t.Errorf("items %q, want %q", got, wantItems)
	}
	if d.Items[5].Size != 63 || !d.Items[5].Modified.Equal(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("rotated item %+v", d.Items[5])
	}
	r := invoke(t, "", "logs", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "watchdog.log.1") || !strings.Contains(r.stdout, "rotated") {
		t.Errorf("--text: %d %q", r.code, r.stdout)
	}
	if code, env := machine(t, "logs", "list", "--limit", "2"); code != 0 || !strings.Contains(string(env.Data), `"next_cursor"`) {
		t.Errorf("--limit 2: %d %s", code, env.Data)
	}
}

// logs show prints redacted, visible, cut lines ordered by time, and its
// filters select by time, text, handle, and count.
func TestLogsShow(t *testing.T) {
	isolate(t)
	stubTools(t)
	plantLogs(t)
	code, env := machine(t, "logs", "show")
	if code != 0 {
		t.Fatalf("exit %d %+v", code, env.Error)
	}
	items := logLines(t, env)
	var order []string
	for _, l := range items {
		order = append(order, fmt.Sprintf("%s:%d", l.File, l.Line))
	}
	// Ordered by time over every file; a line with no time follows the
	// timed line before it in its file; a file with none orders by mtime.
	wantOrder := []string{"watch-session_01a1eac4-f222-7d79-9291-9a8a86d39ec3.log:1", "crash-20261218T080000.000000000Z.txt:1", "crash-20261218T080000.000000000Z.txt:2",
		"watchdog.log.1:1", "watchdog.log:1", "codex-02.log:1", "codex-02.log:2", "codex-02.log:3", "codex-02.log:4", "codex-02.log:5", "codex-02.log:6", "codex-02.log:7", "codex-02.log:8",
		"blocked.log:1", "watchdog.log:2"}
	if !slices.Equal(order, wantOrder) {
		t.Errorf("order\n got %q\nwant %q", order, wantOrder)
	}
	all, _ := json.Marshal(items)
	for _, s := range append(plantedSecrets, "through-the-symlink") {
		if strings.Contains(string(all), s) {
			t.Errorf("show leaked %q", s)
		}
	}
	for _, l := range items {
		switch {
		case l.File == "blocked.log" && !strings.Contains(l.Text, `\u001b[31mred`):
			t.Errorf("control characters not made visible: %q", l.Text)
		case l.File == "codex-02.log" && l.Line == 8 && (len(l.Text) > 4200 || !strings.HasSuffix(l.Text, "… [cut: 5000 bytes]")):
			t.Errorf("long line not cut: %d bytes, ends %q", len(l.Text), l.Text[len(l.Text)-30:])
		case l.File == "watchdog.log" && l.Line == 1 && (l.At == nil || !l.At.Equal(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))):
			t.Errorf("at %v", l.At)
		case l.File == "codex-02.log" && l.Line == 3 && l.At != nil:
			t.Errorf("an untimed line has at %v", l.At)
		}
	}
	// --text prints file:line text, redacted.
	r := invoke(t, "", "logs", "show", "watchdog.log", "--text")
	if r.code != 0 || !strings.HasPrefix(r.stdout, `watchdog.log:1 {"at":"2026-12-18T10:00:00Z"`) || !strings.Contains(r.stdout, "token=<redacted>") || strings.Contains(r.stdout, "s3cret") {
		t.Errorf("--text: %d %q", r.code, r.stdout)
	}
	for _, s := range plantedSecrets {
		if r := invoke(t, "", "logs", "show", "--text"); strings.Contains(r.stdout, s) {
			t.Errorf("--text leaked %q", s)
		}
	}
	pick := func(args ...string) []string {
		t.Helper()
		code, env := machine(t, append([]string{"logs", "show"}, args...)...)
		if code != 0 {
			t.Fatalf("%q: exit %d %+v", args, code, env.Error)
		}
		var got []string
		for _, l := range logLines(t, env) {
			got = append(got, fmt.Sprintf("%s:%d", l.File, l.Line))
		}
		return got
	}
	for _, c := range []struct {
		args []string
		want []string
	}{
		// Since 10:15: one timed watchdog line, and the untimed lines of
		// files modified since (none here: codex-02.log's mtime is 10:05).
		{[]string{"--since", "2026-12-18T10:15:00Z"}, []string{"watchdog.log:2"}},
		{[]string{"--grep", "PERMISSION"}, []string{"blocked.log:1"}},
		// The grep sees the redacted text, so a secret cannot be probed.
		{[]string{"--grep", "s3cret-kv"}, nil},
		{[]string{"--handle", "codex-02"}, []string{"watchdog.log.1:1", "watchdog.log:1", "codex-02.log:1", "codex-02.log:2", "codex-02.log:3",
			"codex-02.log:4", "codex-02.log:5", "codex-02.log:6", "codex-02.log:7", "codex-02.log:8"}},
		{[]string{"--handle", "codex-02", "--tail", "3"}, []string{"codex-02.log:6", "codex-02.log:7", "codex-02.log:8"}},
		{[]string{"--handle", "claude-03"}, []string{"watchdog.log:2"}},
		{[]string{"--tail", "2"}, []string{"blocked.log:1", "watchdog.log:2"}},
		{[]string{"watchdog.log.1", "crash-20261218T080000.000000000Z.txt"}, []string{"crash-20261218T080000.000000000Z.txt:1", "crash-20261218T080000.000000000Z.txt:2", "watchdog.log.1:1"}},
	} {
		if got := pick(c.args...); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %q, want %q", c.args, got, c.want)
		}
	}
	// Untimed lines are kept when their file changed since.
	if got := pick("codex-02.log", "--since", "2026-12-18T10:04:00Z"); len(got) != 8 {
		t.Errorf("untimed lines of a file modified since: %q", got)
	}
	if code, env := machine(t, "logs", "show", "--tail", "2"); code != 0 || !strings.Contains(string(env.Data), `"total":15,"truncated":true`) {
		t.Errorf("--tail total: %s", env.Data)
	}
	check(t, []want{
		{[]string{"logs", "show", "../secret-elsewhere"}, 2, "invalid_input"},
		{[]string{"logs", "show", "link.log"}, 4, "not_found"},
		{[]string{"logs", "show", "sub"}, 4, "not_found"},
		{[]string{"logs", "show", "--since", "yesterday"}, 2, "usage"},
		{[]string{"logs", "show", "--since", "-2h"}, 2, "usage"},
		{[]string{"logs", "show", "--tail", "10001"}, 2, "invalid_input"},
	})
}

// logs export writes a gzipped tar of manifest.json and the redacted logs;
// it refuses an --out inside the state directory or one that exists, and
// --dry-run writes nothing.
func TestLogsExport(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	plantLogs(t)
	state := os.Getenv("COREX_HOME")
	out := filepath.Join(home, "bundle.tar.gz")
	code, env := machine(t, "logs", "export", "--out", out, "--dry-run")
	if _, err := os.Stat(out); code != 0 || !os.IsNotExist(err) || !strings.Contains(string(env.Data), `"written":false`) {
		t.Fatalf("--dry-run: exit %d, %v, %s", code, err, env.Data)
	}
	code, env = machine(t, "logs", "export", "--out", out)
	if code != 0 {
		t.Fatalf("exit %d %+v", code, env.Error)
	}
	st, err := os.Stat(out)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("bundle: %v", err)
	}
	f, _ := os.Open(out)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	entries := map[string][]byte{}
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		entries[h.Name] = b
		names = append(names, h.Name)
		if h.Uid != 0 || h.Uname != "" || h.Mode != 0o600 {
			t.Errorf("%s: uid %d uname %q mode %o", h.Name, h.Uid, h.Uname, h.Mode)
		}
	}
	wantNames := []string{"manifest.json", "logs/blocked.log", "logs/codex-02.log", "logs/crash-20261218T080000.000000000Z.txt",
		"logs/watch-session_01a1eac4-f222-7d79-9291-9a8a86d39ec3.log", "logs/watchdog.log.1", "logs/watchdog.log"}
	if !slices.Equal(names, wantNames) {
		t.Errorf("entries %q", names)
	}
	for name, b := range entries {
		for _, s := range append(plantedSecrets, "through-the-symlink") {
			if strings.Contains(string(b), s) {
				t.Errorf("%s holds %q", name, s)
			}
		}
	}
	var m struct {
		CorexVersion string    `json:"corex_version"`
		CreatedAt    time.Time `json:"created_at"`
		StateDir     string    `json:"state_dir"`
		Files        []struct {
			Name       string    `json:"name"`
			Size       int64     `json:"size"`
			SourceSize int64     `json:"source_size"`
			Mtime      time.Time `json:"mtime"`
			SHA256     string    `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(entries["manifest.json"], &m); err != nil {
		t.Fatal(err)
	}
	if m.CorexVersion != version() || m.StateDir != "~/state" || time.Since(m.CreatedAt) > time.Minute || len(m.Files) != 6 {
		t.Errorf("manifest %+v", m)
	}
	for _, mf := range m.Files {
		b := entries["logs/"+mf.Name]
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != mf.SHA256 || int64(len(b)) != mf.Size {
			t.Errorf("%s: size %d sha %s, bundle has %d bytes", mf.Name, mf.Size, mf.SHA256, len(b))
		}
		if mf.Name == "watchdog.log.1" && (mf.SourceSize != 63 || !mf.Mtime.Equal(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC))) {
			t.Errorf("rotated entry %+v", mf)
		}
	}
	if !strings.Contains(string(entries["logs/codex-02.log"]), strings.Repeat("y", 5000)) {
		t.Error("the bundle cut a long line")
	}
	// The same selection as show.
	sel := filepath.Join(home, "sel.tar.gz")
	if code, env := machine(t, "logs", "export", "--out", sel, "--handle", "claude-03", "--dry-run"); code != 0 || !strings.Contains(string(env.Data), `"name":"watchdog.log"`) || strings.Contains(string(env.Data), "blocked.log") {
		t.Errorf("--handle: %d %s", code, env.Data)
	}
	inside := filepath.Join(state, "logs", "x.tar.gz")
	check(t, []want{
		{[]string{"logs", "export", "--out", out}, 5, "conflict"},
		{[]string{"logs", "export", "--out", out, "--dry-run"}, 5, "conflict"},
		{[]string{"logs", "export", "--out", inside}, 5, "failed_precondition"},
		{[]string{"logs", "export", "--out", inside, "--dry-run"}, 5, "failed_precondition"},
		{[]string{"logs", "export", "--out", state}, 5, "failed_precondition"},
		{[]string{"logs", "export", "--out", filepath.Join(home, "missing", "x.tar.gz")}, 2, "invalid_input"},
		{[]string{"logs", "export", "--out", sel, "nope.log"}, 4, "not_found"},
	})
	// Through a symlink to the state directory too.
	alias := filepath.Join(home, "state-alias")
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}
	check(t, []want{{[]string{"logs", "export", "--out", filepath.Join(alias, "x.tar.gz")}, 5, "failed_precondition"}})
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Error("a refused export wrote under the state directory")
	}
}

// show and export are the Operator's: a run in the delegated lane, an agent's
// or not, is refused with exit 6 before any log is read, while list stays
// anyone's read. An agent outside every Epic reads them, redacted.
func TestLogsGuard(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	plantLogs(t)
	state := os.Getenv("COREX_HOME")
	out := filepath.Join(home, "b.tar.gz")
	// An Epic's worker, the test process under it, is no Operator.
	st := store.Store{P: store.Paths{Home: state}}
	if err := st.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: "unix:///t.sock", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if err := putAgent(st, testAgent{Handle: "codex-08", Kind: core.Codex, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:above",
		SessionID: "session:epic", WindowID: "window:1", AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	runInPane(t, st, "block:above")
	before := treeStat(t, state)
	for _, session := range []string{"an-agent", ""} {
		t.Setenv("CLAUDE_CODE_SESSION_ID", session)
		check(t, []want{
			{[]string{"logs", "show"}, 6, "guard_denied"},
			{[]string{"logs", "export", "--out", out}, 6, "guard_denied"},
			{[]string{"logs", "export", "--out", out, "--dry-run"}, 6, "guard_denied"},
			{[]string{"logs", "list"}, 0, ""},
		})
		for _, mode := range []string{"--json", "--text"} {
			r := invoke(t, "", "logs", "show", "watchdog.log", mode)
			if r.code != 6 || !strings.Contains(r.stdout+r.stderr, "guard_denied") && !strings.Contains(r.stdout+r.stderr, "operator_only") {
				t.Errorf("session %q %s: exit %d %q %q", session, mode, r.code, r.stdout, r.stderr)
			}
			for _, s := range plantedSecrets {
				if strings.Contains(r.stdout+r.stderr, s) {
					t.Errorf("a refusal printed %q", s)
				}
			}
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("a refused export wrote its bundle")
	}
	if after := treeStat(t, state); !slices.Equal(before, after) {
		t.Errorf("a refusal changed the state directory:\nbefore %q\nafter  %q", before, after)
	}
	runInPane(t, st, "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "an-agent")
	r := invoke(t, "", "logs", "show", "--json")
	if r.code != 0 {
		t.Errorf("an agent's logs show: exit %d %s", r.code, r.stdout)
	}
	for _, s := range plantedSecrets {
		if strings.Contains(r.stdout, s) {
			t.Errorf("an agent's logs show printed %q", s)
		}
	}
}

// A verified Epic agent refused on logs show or export gets the same
// refusal any guarded command gives it (exit 6, its reason, the lead's
// hint), and the refusal writes nothing: no guard_denied row, no change
// under the state directory. Another guarded command still keeps its row.
func TestLogsRefusalOfAnEpicAgentWritesNoState(t *testing.T) {
	s, _, hub := epicAttentionWorld(t, "claude-01")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
	plantLogs(t)
	state := os.Getenv("COREX_HOME")
	before := treeStat(t, state)
	for _, args := range [][]string{
		{"logs", "show"},
		{"logs", "show", "watchdog.log", "--since", "2h"},
		{"logs", "export", "--out", filepath.Join(t.TempDir(), "b.tar.gz")},
	} {
		code, env := machine(t, args...)
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "operator_only" || !strings.Contains(env.Error.Hint, "corex epic attention") {
			t.Errorf("%q: exit %d %+v", args, code, env.Error)
		}
	}
	if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
		t.Errorf("a logs refusal kept rows: %+v %v", entries, err)
	}
	if after := treeStat(t, state); !slices.Equal(before, after) {
		t.Errorf("a logs refusal changed the state directory:\nbefore %q\nafter  %q", before, after)
	}
	if code, _ := machine(t, "trust", "grant", t.TempDir()); code != 6 {
		t.Fatalf("trust grant: exit %d", code)
	}
	if entries, err := s.HubInbox(hub); err != nil || len(entries) != 1 {
		t.Errorf("trust grant's refusal kept %d rows (%v), want 1", len(entries), err)
	}
}
