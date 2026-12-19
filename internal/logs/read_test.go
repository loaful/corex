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
