package logs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	lines, _, err := Show(dir, Query{})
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
	lines, _, err := Show(dir, Query{})
	if err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	for _, l := range lines {
		shown.WriteString(l.Text + "\n")
	}
	res, err := Export(ExportRequest{Dir: dir, StateHome: state, Out: filepath.Join(t.TempDir(), "b.tar.gz"), DryRun: true})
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
