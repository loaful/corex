package logs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func openDir(t *testing.T, path string) *Dir {
	t.Helper()
	d, err := OpenDir(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// A private key block cut short inside one entry ends at the next entry
// with a time of its own, while a block that spans untimed lines hides
// each of them.
func TestShowEndsACutKeyBlockAtTheNextEntry(t *testing.T) {
	dir := t.TempDir()
	body := `{"at":"2026-12-18T10:00:00Z","handle":"codex-02","detail":"screen: -----BEGIN RSA PRIVATE KEY-----\nMIIEcutBody` + "\n" +
		`{"at":"2026-12-18T10:01:00Z","handle":"codex-02","detail":"ordinary"}` + "\n" +
		"2026-12-18T10:02:00Z dump\n-----BEGIN PRIVATE KEY-----\nMIIEspanBody\n-----END PRIVATE KEY-----\nafter\n"
	if err := os.WriteFile(filepath.Join(dir, "watchdog.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, _, err := openDir(t, dir).Show(Query{})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.Text)
	}
	all := strings.Join(texts, "\n")
	if strings.Contains(all, "MIIEcutBody") || strings.Contains(all, "MIIEspanBody") {
		t.Errorf("a key body leaked:\n%s", all)
	}
	if len(texts) != 7 || texts[1] != `{"at":"2026-12-18T10:01:00Z","handle":"codex-02","detail":"ordinary"}` || texts[4] != "<redacted>" || texts[6] != "after" {
		t.Errorf("lines %q", texts)
	}
}

// shapeSecrets are the secrets of the second review's shapes, each planted
// in a log line of its own kind.
var shapeSecrets = []string{"glsecretUSERINFO1", "USERONLYTOKEN2", "ARGVTOKEN3", "ARGVPW4", "ARGVKEY5", "ARGV SECRET6", "ARGVAUTH7",
	"987654321", "NESTED8", "ARR9", "ENVKEY10", "ENVCRED11", "ENVAUTH12", "RESV13", "CONS14", "RESV15", "RESV16"}

func plantShapes(t *testing.T, dir string) {
	t.Helper()
	body := "2026-12-18T10:00:00Z git push https://oauth2:glsecretUSERINFO1@gitlab.example.com/x.git and https://USERONLYTOKEN2@github.com/x\n" +
		`2026-12-18T10:01:00Z run tool --token ARGVTOKEN3 --password=ARGVPW4 --api-key ARGVKEY5 --secret "ARGV SECRET6" --auth ARGVAUTH7` + "\n" +
		`{"at":"2026-12-18T10:02:00Z","handle":"codex-02","access_token":987654321,"client_secret":{"v":"NESTED8"},"api_key":["ARR9"],"refresh_token":true,"input_tokens":1234}` + "\n" +
		"2026-12-18T10:03:00Z env AWS_ACCESS_KEY_ID=ENVKEY10 MY_CREDENTIALS=ENVCRED11 GH_AUTH=ENVAUTH12\n" +
		`2026-12-18T10:04:00Z launch COREX_RESERVATION=RESV13 COREX_CONSULT=CONS14 {"COREX_RESERVATION":"RESV15"} ["env","COREX_RESERVATION=RESV16","claude"]` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "hooks.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every secret shape is hidden from Show and from an Export bundle, while
// what names it (and a token counter) stays.
func TestShowAndExportHideEverySecretShape(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	plantShapes(t, dir)
	lines, _, err := openDir(t, dir).Show(Query{})
	if err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	for _, l := range lines {
		shown.WriteString(l.Text + "\n")
	}
	res, err := Export(ExportRequest{Logs: openDir(t, dir), StateHome: state, Out: filepath.Join(t.TempDir(), "b.tar.gz"), DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	var bundled strings.Builder
	for _, f := range res.Files {
		bundled.Write(f.data)
	}
	for what, text := range map[string]string{"show": shown.String(), "export": bundled.String()} {
		for _, s := range shapeSecrets {
			if strings.Contains(text, s) {
				t.Errorf("%s leaked %q", what, s)
			}
		}
		for _, keep := range []string{"https://<redacted>@gitlab.example.com/x.git", "--token <redacted>", "--password=<redacted>", `"input_tokens":1234`, "AWS_ACCESS_KEY_ID=<redacted>", "COREX_CONSULT=<redacted>"} {
			if !strings.Contains(text, keep) {
				t.Errorf("%s lacks %q:\n%s", what, keep, text)
			}
		}
	}
}

// An opened Dir reads the directory it opened: the logs path swapped for a
// symlink afterwards reads nothing through it, and a file swapped for a
// symlink (even to a log beside it) is not followed.
func TestDirReadsTheDirectoryItOpened(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "logs")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "hooks.log"), []byte("2026-12-18T10:00:00Z original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := openDir(t, path)
	// Swap the path: the real directory moves away, and logs becomes a
	// symlink to a directory of other files.
	other := filepath.Join(state, "identities")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "hooks.log"), []byte("2026-12-18T10:00:00Z through-the-swap\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "swapped.log"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	files, err := d.List()
	if err != nil || len(files) != 1 || files[0].Name != "hooks.log" {
		t.Fatalf("listing after the swap: %+v %v", files, err)
	}
	lines, _, err := d.Show(Query{})
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0].Text, "original") {
		t.Fatalf("lines after the swap: %+v %v", lines, err)
	}
	// A path that is a symlink is refused when opened.
	if _, err := OpenDir(path); err == nil {
		t.Error("OpenDir followed a symlink")
	}
	// A listed file replaced by a symlink to its neighbour is not followed.
	real := path + ".real"
	if err := os.WriteFile(filepath.Join(real, "watchdog.log"), []byte("wd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(real, "hooks.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("watchdog.log", filepath.Join(real, "hooks.log")); err != nil {
		t.Fatal(err)
	}
	if fd, err := d.open("hooks.log"); fd != nil || err != nil {
		t.Errorf("opened a symlink: %v %v", fd, err)
	}
}

// A key block that rotated mid-block (BEGIN in hooks.log.1, the rest in
// hooks.log) hides its continuation, also when only hooks.log is read.
func TestKeyBlockAcrossARotationStaysHidden(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := "2026-12-18T10:00:00Z SessionStart block=b: ok\n2026-12-18T10:01:00Z SessionStart block=b: dump -----BEGIN RSA PRIVATE KEY-----\nMIIErotatedBODY1\n"
	cur := "MIIErotatedBODY2\n-----END RSA PRIVATE KEY-----\n2026-12-18T10:02:00Z SessionStart block=b: after\n"
	for name, body := range map[string]string{"hooks.log.1": old, "hooks.log": cur} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := openDir(t, dir)
	for _, names := range [][]string{nil, {"hooks.log"}, {"hooks.log", "hooks.log.1"}} {
		lines, _, err := d.Show(Query{Names: names})
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for _, l := range lines {
			text.WriteString(l.File + ": " + l.Text + "\n")
		}
		res, err := Export(ExportRequest{Logs: d, StateHome: state, Out: filepath.Join(t.TempDir(), "b.tar.gz"), Query: Query{Names: names}, DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range res.Files {
			text.Write(f.data)
		}
		if strings.Contains(text.String(), "MIIErotated") || !strings.Contains(text.String(), "after") {
			t.Errorf("names %q:\n%s", names, text.String())
		}
	}
}

// --tail keeps the last lines by time over every file, not by their place
// in a file; at equal times a .1 generation comes before its current file.
func TestTailKeepsTheLatestByTime(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"summon.log":     `{"at":"2026-12-18T12:00:00Z","target":"late"}` + "\n" + `{"at":"2026-12-18T11:00:00Z","target":"early"}` + "\n",
		"watchdog.log.1": `{"at":"2026-12-18T09:00:00Z","step":"old"}` + "\n",
		"watchdog.log":   `{"at":"2026-12-18T09:00:00Z","step":"new"}` + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := openDir(t, dir)
	pick := func(q Query) []string {
		t.Helper()
		lines, _, err := d.Show(q)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, l := range lines {
			got = append(got, l.File+":"+strconv.Itoa(l.Line))
		}
		return got
	}
	for _, c := range []struct {
		q    Query
		want string
	}{
		{Query{Tail: 1}, "summon.log:1"},
		{Query{Tail: 2}, "summon.log:2,summon.log:1"},
		{Query{Names: []string{"watchdog.log", "watchdog.log.1"}, Tail: 1}, "watchdog.log:1"},
		{Query{Names: []string{"watchdog.log", "watchdog.log.1"}, Tail: 2}, "watchdog.log.1:1,watchdog.log:1"},
		{Query{}, "watchdog.log.1:1,watchdog.log:1,summon.log:2,summon.log:1"},
	} {
		if got := strings.Join(pick(c.q), ","); got != c.want {
			t.Errorf("%+v: got %s, want %s", c.q, got, c.want)
		}
	}
}

// JSON is redacted by its structure, at any depth: a secret key's whole
// value of any type, JSON inside a JSON string (twice over), and a quoted
// argv value with escaped quotes; JSON that does not decode hides from a
// secret key to the end of the line. Lines without a secret keep every byte.
func TestShowAndExportRedactJSONByStructure(t *testing.T) {
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	inner := enc(map[string]any{"l1": map[string]any{"l2": map[string]any{"password": 31337}}})
	twice := enc(map[string]any{"wrap": inner})
	ordinary := `{"at":"2026-12-18T10:07:00Z", "handle": "codex-02",  "input_tokens":1234, "detail":"{\"step\": \"ok\"}"}`
	body := strings.Join([]string{
		`{"at":"2026-12-18T10:00:00Z","client_secret":{"inner":{"deep":"NESTEDOBJ1"}},"handle":"codex-02"}`,
		`{"at":"2026-12-18T10:01:00Z","api_key":[["NESTEDARR2"],{"x":"NESTEDARR3"}]}`,
		`{"at":"2026-12-18T10:02:00Z","detail":"{\"access_token\":424242,\"x\":1}"}`,
		`2026-12-18T10:03:00Z run tool --token "a\"QUOTED4 TAIL4 d" --next`,
		enc(map[string]any{"at": "2026-12-18T10:04:00Z", "cmd": `tool --token "a\"QUOTED5 TAIL5 d" --next`}),
		enc(map[string]any{"at": "2026-12-18T10:05:00Z", "detail": twice}),
		`{"at":"2026-12-18T10:06:00Z","client_secret":{"v":"TRUNC6`,
		ordinary,
	}, "\n") + "\n"
	state := t.TempDir()
	dir := filepath.Join(state, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "watchdog.log"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	d := openDir(t, dir)
	lines, _, err := d.Show(Query{})
	if err != nil {
		t.Fatal(err)
	}
	var shown []string
	for _, l := range lines {
		shown = append(shown, l.Text)
	}
	res, err := Export(ExportRequest{Logs: d, StateHome: state, Out: filepath.Join(t.TempDir(), "b.tar.gz"), DryRun: true})
	if err != nil || len(res.Files) != 1 {
		t.Fatal(res, err)
	}
	for what, text := range map[string]string{"show": strings.Join(shown, "\n"), "export": string(res.Files[0].data)} {
		for _, s := range []string{"NESTEDOBJ1", "NESTEDARR2", "NESTEDARR3", "424242", "QUOTED4", "TAIL4", "QUOTED5", "TAIL5", "31337", "TRUNC6"} {
			if strings.Contains(text, s) {
				t.Errorf("%s leaked %q:\n%s", what, s, text)
			}
		}
		for _, keep := range []string{`"client_secret":"<redacted>","handle":"codex-02"`, `--next`, ordinary, `"l2`} {
			if !strings.Contains(text, keep) {
				t.Errorf("%s lacks %q:\n%s", what, keep, text)
			}
		}
	}
}

// A key block that spans more than one rotation, written as appendCapped
// writes it (a 35-byte cap): its BEGIN is gone, its body runs across
// hooks.log.1 and hooks.log, and its END is in hooks.log. The body and the
// END stay hidden however the files are selected; a body after a BEGIN in
// the same pair that never reaches an END stays hidden too.
func TestKeyBlockAcrossTwoRotationsFailsClosed(t *testing.T) {
	write := func(dir string, lines ...string) {
		t.Helper()
		for _, l := range lines {
			if err := appendCapped(filepath.Join(dir, "hooks.log"), []byte(l), 35, lockWait); err != nil {
				t.Fatal(err)
			}
		}
	}
	show := func(dir string, names []string) string {
		t.Helper()
		d := openDir(t, dir)
		lines, _, err := d.Show(Query{Names: names})
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, l := range lines {
			b.WriteString(l.File + ": " + l.Text + "\n")
		}
		res, err := Export(ExportRequest{Logs: d, StateHome: filepath.Join(t.TempDir(), "state"), Out: filepath.Join(t.TempDir(), "b.tar.gz"), Query: Query{Names: names}, DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range res.Files {
			b.Write(f.data)
		}
		return b.String()
	}
	orphan := filepath.Join(t.TempDir(), "logs")
	write(orphan, "-----BEGIN RSA PRIVATE KEY-----", "MIIEorphanBODY01", "MIIEorphanBODY02", "QQ==", "-----END RSA PRIVATE KEY-----")
	if b, _ := os.ReadFile(filepath.Join(orphan, "hooks.log.1")); string(b) != "MIIEorphanBODY01\nMIIEorphanBODY02\n" {
		t.Fatalf("hooks.log.1 = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(orphan, "hooks.log")); string(b) != "QQ==\n-----END RSA PRIVATE KEY-----\n" {
		t.Fatalf("hooks.log = %q", b)
	}
	open := filepath.Join(t.TempDir(), "logs")
	write(open, "-----BEGIN RSA PRIVATE KEY-----", "MIIEopenBODY0001", "MIIEopenBODY0002")
	for _, c := range []struct {
		dir, leak string
	}{{orphan, "orphan"}, {orphan, "QQ=="}, {orphan, "-----END"}, {open, "MIIEopen"}} {
		for _, names := range [][]string{nil, {"hooks.log"}, {"hooks.log.1"}} {
			if text := show(c.dir, names); strings.Contains(text, c.leak) {
				t.Errorf("names %q leaked %q:\n%s", names, c.leak, text)
			}
		}
	}
}
