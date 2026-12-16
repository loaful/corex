package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

func TestReadJSONMissingFile(t *testing.T) {
	type sample struct {
		Name string `json:"name"`
	}
	path := filepath.Join(t.TempDir(), "missing.json")
	got := sample{Name: "unchanged"}
	ok, err := readJSON(path, &got)
	if err != nil {
		t.Fatalf("readJSON missing file error = %v, want nil", err)
	}
	if ok {
		t.Fatalf("readJSON missing file ok = true, want false")
	}
	if got.Name != "unchanged" {
		t.Fatalf("readJSON missing file mutated destination: got %+v", got)
	}
}

func TestReadJSONCorruptJSON(t *testing.T) {
	type sample struct {
		Name string `json:"name"`
	}
	path := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var got sample
	ok, err := readJSON(path, &got)
	if ok {
		t.Fatalf("readJSON corrupt file ok = true, want false")
	}
	if err == nil {
		t.Fatalf("readJSON corrupt file error = nil, want decode error")
	}
	wantPrefix := "decode " + path + ": "
	if !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("readJSON corrupt error = %q, want prefix %q", err.Error(), wantPrefix)
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("readJSON corrupt error = %v (%T), want wrapped *json.SyntaxError", err, err)
	}
}

func TestReadJSONReadError(t *testing.T) {
	dir := t.TempDir()
	var got map[string]any
	ok, err := readJSON(dir, &got)
	if ok {
		t.Fatalf("readJSON on directory ok = true, want false")
	}
	if err == nil {
		t.Fatalf("readJSON on directory error = nil, want read error")
	}
	if strings.HasPrefix(err.Error(), "decode ") {
		t.Fatalf("readJSON on directory wrapped as decode error: %v", err)
	}
}

func TestWriteJSONAtomicAndParentDirs(t *testing.T) {
	type sample struct {
		ID    string `json:"id"`
		Count int    `json:"count"`
	}
	dir := filepath.Join(t.TempDir(), "nested", "state")
	path := filepath.Join(dir, "record.json")

	first := sample{ID: "one", Count: 1}
	if err := writeJSON(path, first); err != nil {
		t.Fatalf("writeJSON first: %v", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat parent dir: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("parent path %s is not a directory", dir)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0o700 {
		t.Fatalf("parent dir perm = %o, want 0700", gotPerm)
	}

	if fi, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, want 0600: state files are the user's alone", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	wantRaw := []byte(`{"id":"one","count":1}` + "\n")
	if !bytes.Equal(raw, wantRaw) {
		t.Fatalf("raw written bytes = %q, want %q", raw, wantRaw)
	}

	var got sample
	ok, err := readJSON(path, &got)
	if err != nil || !ok {
		t.Fatalf("readJSON after write = (%v, %v), want (true, nil)", ok, err)
	}
	if got != first {
		t.Fatalf("readJSON got %+v, want %+v", got, first)
	}

	// Overwrite atomically and verify no temp files remain.
	second := sample{ID: "two", Count: 2}
	if err := writeJSON(path, second); err != nil {
		t.Fatalf("writeJSON second: %v", err)
	}
	got = sample{}
	ok, err = readJSON(path, &got)
	if err != nil || !ok {
		t.Fatalf("readJSON after overwrite = (%v, %v), want (true, nil)", ok, err)
	}
	if got != second {
		t.Fatalf("readJSON after overwrite got %+v, want %+v", got, second)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "record.json" {
		t.Fatalf("unexpected entries in %s after atomic writes: %v", dir, entries)
	}
}

func TestWriteJSONMarshalError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad", "record.json")
	if err := writeJSON(path, make(chan int)); err == nil {
		t.Fatalf("writeJSON with unmarshalable value error = nil, want error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no file created on marshal error, got stat err = %v", err)
	}
}

// TestLegacyCompactJSONRoundTrip verifies that records previously written as
// compact JSON without a trailing newline (PutEpisode, PutHealthMark,
// PutTurnError, PutSummon, PutReservation, PutConsult) remain readable,
// updatable via writeJSON (which appends a trailing newline), and re-readable
// with semantic compatibility checked on parsed values rather than raw bytes.
func TestLegacyCompactJSONRoundTrip(t *testing.T) {
	writeLegacyCompact := func(t *testing.T, path string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal legacy fixture: %v", err)
		}
		if bytes.HasSuffix(b, []byte("\n")) {
			t.Fatalf("legacy fixture unexpectedly has trailing newline: %q", b)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("MkdirAll %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatalf("WriteFile legacy fixture %s: %v", path, err)
		}
	}

	assertTrailingNewline := func(t *testing.T, path string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile %s: %v", path, err)
		}
		if !bytes.HasSuffix(raw, []byte("\n")) {
			t.Fatalf("updated file %s missing trailing newline: %q", path, raw)
		}
	}

	t0 := time.Date(2026, 12, 15, 1, 2, 3, 0, time.UTC)
	t1 := t0.Add(2 * time.Minute)
	s := Store{P: Paths{Home: t.TempDir()}}

	t.Run("Episode", func(t *testing.T) {
		legacy := core.Episode{
			ID:        "ep-1",
			Handle:    "claude-01",
			Block:     "block:1",
			PID:       1234,
			Session:   "session:a",
			StartedAt: t0,
			Window:    "win:1",
			Attempts:  1,
		}
		path := s.episodePath(legacy.Block)
		writeLegacyCompact(t, path, legacy)

		got, ok, err := s.Episode(legacy.Block)
		if err != nil || !ok {
			t.Fatalf("Episode(legacy) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, legacy) {
			t.Fatalf("Episode(legacy) = %+v, want %+v", got, legacy)
		}

		updated := legacy
		updated.Attempts = 2
		updated.Reported = map[string]time.Time{core.ReportDraft: t1}
		if err := s.PutEpisode(updated); err != nil {
			t.Fatalf("PutEpisode: %v", err)
		}
		assertTrailingNewline(t, path)

		got, ok, err = s.Episode(legacy.Block)
		if err != nil || !ok {
			t.Fatalf("Episode(updated) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, updated) {
			t.Fatalf("Episode(updated) = %+v, want %+v", got, updated)
		}
	})

	t.Run("HealthMark", func(t *testing.T) {
		block := "block:health"
		legacy := HealthMark{
			HealthBy:    "turn-1",
			LastHungID:  "call-1",
			LastStallAt: t0,
		}
		path := s.healthPath(block)
		writeLegacyCompact(t, path, legacy)

		got, err := s.HealthMark(block)
		if err != nil {
			t.Fatalf("HealthMark(legacy) error = %v", err)
		}
		if !reflect.DeepEqual(got, legacy) {
			t.Fatalf("HealthMark(legacy) = %+v, want %+v", got, legacy)
		}

		updated := legacy
		updated.BlockedSince = t1
		updated.BlockedTold = true
		updated.BlockedBy = "turn-2"
		if err := s.PutHealthMark(block, updated); err != nil {
			t.Fatalf("PutHealthMark: %v", err)
		}
		assertTrailingNewline(t, path)

		got, err = s.HealthMark(block)
		if err != nil {
			t.Fatalf("HealthMark(updated) error = %v", err)
		}
		if !reflect.DeepEqual(got, updated) {
			t.Fatalf("HealthMark(updated) = %+v, want %+v", got, updated)
		}
	})

	t.Run("TurnError", func(t *testing.T) {
		h := core.Handle("claude-01")
		legacy := TurnError{At: t0, By: "turn-1"}
		path := s.turnErrorPath(h)
		writeLegacyCompact(t, path, legacy)

		got, ok, err := s.TurnError(h)
		if err != nil || !ok {
			t.Fatalf("TurnError(legacy) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, legacy) {
			t.Fatalf("TurnError(legacy) = %+v, want %+v", got, legacy)
		}

		updated := TurnError{At: t1, By: "turn-2"}
		if err := s.PutTurnError(h, updated); err != nil {
			t.Fatalf("PutTurnError: %v", err)
		}
		assertTrailingNewline(t, path)

		got, ok, err = s.TurnError(h)
		if err != nil || !ok {
			t.Fatalf("TurnError(updated) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, updated) {
			t.Fatalf("TurnError(updated) = %+v, want %+v", got, updated)
		}
	})

	t.Run("TurnLimit", func(t *testing.T) {
		h := core.Handle("claude-01")
		legacy := TurnLimit{At: t0, By: "turn-1", Detail: "usage limit"}
		path := s.turnLimitPath(h)
		writeLegacyCompact(t, path, legacy)

		got, ok, err := s.TurnLimit(h)
		if err != nil || !ok || !reflect.DeepEqual(got, legacy) {
			t.Fatalf("TurnLimit(legacy) = (%+v, %v, %v), want %+v", got, ok, err, legacy)
		}
		updated := TurnLimit{At: t1, By: "turn-2"}
		if err := s.PutTurnLimit(h, updated); err != nil {
			t.Fatalf("PutTurnLimit: %v", err)
		}
		assertTrailingNewline(t, path)
		got, ok, err = s.TurnLimit(h)
		if err != nil || !ok || !reflect.DeepEqual(got, updated) {
			t.Fatalf("TurnLimit(updated) = (%+v, %v, %v), want %+v", got, ok, err, updated)
		}
	})

	t.Run("Summon", func(t *testing.T) {
		token := "tok-summon-1"
		legacy := Summon{
			Parent:  "lead-01",
			Depth:   1,
			For:     "worker",
			Session: "session:a",
			At:      t0,
		}
		path := s.summonPath(token)
		writeLegacyCompact(t, path, legacy)

		got, ok, err := s.Summon(token)
		if err != nil || !ok {
			t.Fatalf("Summon(legacy) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, legacy) {
			t.Fatalf("Summon(legacy) = %+v, want %+v", got, legacy)
		}

		updated := legacy
		updated.Depth = 2
		updated.At = t1
		if err := s.PutSummon(token, updated); err != nil {
			t.Fatalf("PutSummon: %v", err)
		}
		assertTrailingNewline(t, path)

		got, ok, err = s.Summon(token)
		if err != nil || !ok {
			t.Fatalf("Summon(updated) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, updated) {
			t.Fatalf("Summon(updated) = %+v, want %+v", got, updated)
		}
	})

	t.Run("Reservation", func(t *testing.T) {
		token := "tok-res-1"
		legacy := Reservation{
			Handle: "codex-01",
			Kind:   core.Codex,
			At:     t0,
		}
		path := s.reservationPath(token)
		writeLegacyCompact(t, path, legacy)

		got, ok, err := s.ReservationOf(token)
		if err != nil || !ok {
			t.Fatalf("ReservationOf(legacy) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, legacy) {
			t.Fatalf("ReservationOf(legacy) = %+v, want %+v", got, legacy)
		}

		updated := legacy
		updated.At = t1
		if err := s.PutReservation(token, updated); err != nil {
			t.Fatalf("PutReservation: %v", err)
		}
		assertTrailingNewline(t, path)

		got, ok, err = s.ReservationOf(token)
		if err != nil || !ok {
			t.Fatalf("ReservationOf(updated) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, updated) {
			t.Fatalf("ReservationOf(updated) = %+v, want %+v", got, updated)
		}
	})

	t.Run("Consult", func(t *testing.T) {
		legacy := ConsultReceipt{
			ID:          "consult-1",
			OpID:        "op-consult-1",
			RequestHash: "sha256:abc",
			Server:      "unix:///t.sock",
			SessionID:   "session:a",
			Harness:     core.Claude,
			Cwd:         "/tmp/repo",
			Name:        "reviewer",
			State:       ConsultPending,
			OpenedAt:    t0,
		}
		path := s.consultPath(legacy.ID)
		writeLegacyCompact(t, path, legacy)

		got, ok, err := s.Consult(legacy.ID)
		if err != nil || !ok {
			t.Fatalf("Consult(legacy) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, legacy) {
			t.Fatalf("Consult(legacy) = %+v, want %+v", got, legacy)
		}

		updated := legacy
		updated.State = ConsultBound
		updated.Window = "win:2"
		updated.Block = "block:2"
		if err := s.PutConsult(updated); err != nil {
			t.Fatalf("PutConsult: %v", err)
		}
		assertTrailingNewline(t, path)

		got, ok, err = s.Consult(legacy.ID)
		if err != nil || !ok {
			t.Fatalf("Consult(updated) = (%+v, %v, %v), want ok", got, ok, err)
		}
		if !reflect.DeepEqual(got, updated) {
			t.Fatalf("Consult(updated) = %+v, want %+v", got, updated)
		}
	})
}

// Every migrated writer keeps the state file private (0600), whatever the
// umask, including PutTurnLimit, which the consolidation also covers.
func TestMigratedWritersKeepFilesPrivate(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if err := s.PutTurnLimit("claude-01", TurnLimit{}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutTab(Tab{WindowID: "window:w", SessionID: "session:s"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{s.turnLimitPath("claude-01"), s.tabPath("window:w")} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: mode %v, want 0600", path, fi.Mode().Perm())
		}
		raw, _ := os.ReadFile(path)
		if !bytes.HasSuffix(raw, []byte("}\n")) {
			t.Fatalf("%s: %q, want compact JSON and one newline", path, raw)
		}
	}
}
