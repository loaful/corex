package amq

import (
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkReadHeader reads the header of one message file, as the arrival
// gate does for each unread message.
func BenchmarkReadHeader(b *testing.B) {
	path := filepath.Join(b.TempDir(), "m.md")
	msg := "---json\n" + `{"schema":1,"id":"m","from":"codex-01","to":["claude-02"],"thread":"p2p/claude-02__codex-01","subject":"task","created":"2026-12-18T00:00:00Z","labels":["corex"],"priority":"normal","kind":"todo","context":{"corex":{"token":"0123456789abcdef0123456789abcdef"}}}` + "\n---\n\na body of an ordinary length, a line or two of work to do\n"
	if err := os.WriteFile(path, []byte(msg), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if h, err := ReadFileHeader(path); err != nil || h.ID != "m" {
			b.Fatalf("%+v %v", h, err)
		}
	}
}
