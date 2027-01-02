package githooks

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// release.yml publishes only the files whose SHA256SUMS the message of the
// final tag pins: others are refused, and so is a message that pins none.
func TestAReleaseIsOfTheFilesItsTagPins(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	root := filepath.Dir(hooksDir(t))
	dir := t.TempDir()
	approved, rebuilt := filepath.Join(dir, "approved"), filepath.Join(dir, "rebuilt")
	pin := map[string]string{}
	for file, text := range map[string]string{approved: "aa  tool_linux.tar.gz\n", rebuilt: "bb  tool_linux.tar.gz\n"} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		pin[file] = fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	}
	line := `{"rc_tag":"v1.2.0-rc.2","gate":{"run_id":7},"asset_manifest_sha256":"` + pin[approved] + `","commit":"c0"}`
	const differ, none = "not the files that were approved", "pins no SHA-256"
	for _, c := range []struct{ name, file, message, refusal string }{
		{"the approved files", approved, "v1.2.0\n" + line + "\n\nNotes.\n", ""},
		{"files of another run", rebuilt, "v1.2.0\n" + line + "\n\nNotes.\n", differ},
		{"no pin", approved, "v1.2.0\n\nNotes.\n", none},
		{"a pin in the notes alone", approved, "v1.2.0\n\nNotes.\n" + line + "\n", none},
		{"the notes name another", rebuilt, "v1.2.0\n" + line + "\n\n" + strings.ReplaceAll(line, pin[approved], pin[rebuilt]) + "\n", differ},
		{"two pins", approved, "v1.2.0\n" + line + "\n" + line + "\n\nNotes.\n", none},
		{"a cut pin", approved, "v1.2.0\n" + strings.Replace(line, pin[approved], pin[approved][:12], 1) + "\n\nNotes.\n", none},
		{"no JSON", approved, "v1.2.0\n{" + pin[approved] + "\n\nNotes.\n", none},
		{"no message", approved, "", none},
		{"no files", filepath.Join(dir, "gone"), "v1.2.0\n" + line + "\n\nNotes.\n", "there is no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(filepath.Join(root, "scripts", "check-release-pin.sh"), c.file)
			cmd.Stdin = strings.NewReader(c.message)
			out, err := cmd.CombinedOutput()
			if c.refusal == "" && err != nil || c.refusal != "" && (cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), c.refusal)) {
				t.Errorf("exit %d: %s", cmd.ProcessState.ExitCode(), out)
			}
		})
	}

	// The publish job asks before it runs or uploads any of the files.
	b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, publish, _ := strings.Cut(string(b), "\n  publish:\n")
	before, _, asks := strings.Cut(publish, "| scripts/check-release-pin.sh dist/SHA256SUMS\n")
	if !asks || strings.Contains(before, "tar -C") || strings.Contains(before, "gh release create") {
		t.Error("release.yml runs or publishes the files before it checks the pin, or never checks it")
	}
}
