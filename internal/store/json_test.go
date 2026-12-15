package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
