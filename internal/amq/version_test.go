package amq

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeFakeAMQ(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "amq")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestCheckVersion(t *testing.T) {
	t.Run("old semver returns ErrAmqTooOld", func(t *testing.T) {
		bin := writeFakeAMQ(t, `echo "amq version 0.160.0"`)
		ver, err := CheckVersion(context.Background(), bin)
		if ver != "0.160.0" || !errors.Is(err, ErrAmqTooOld) {
			t.Fatalf("got ver=%q err=%v, want 0.160.0 and ErrAmqTooOld", ver, err)
		}
	})

	t.Run("exact minimum version passes", func(t *testing.T) {
		bin := writeFakeAMQ(t, `echo "amq 0.172.0"`)
		ver, err := CheckVersion(context.Background(), bin)
		if err != nil || ver != "0.172.0" {
			t.Fatalf("got ver=%q err=%v, want 0.172.0 and nil", ver, err)
		}
	})

	t.Run("newer version passes", func(t *testing.T) {
		bin := writeFakeAMQ(t, `echo "v0.202.0"`)
		ver, err := CheckVersion(context.Background(), bin)
		if err != nil || ver != "0.202.0" {
			t.Fatalf("got ver=%q err=%v, want 0.202.0 and nil", ver, err)
		}
	})

	t.Run("dev build falls back to init --help with --add", func(t *testing.T) {
		bin := writeFakeAMQ(t, `
case "$*" in
  *--version*) echo "amq dev" ;;
  *init*--help*) echo "Usage: amq init --root DIR --agents LIST --add" ;;
esac`)
		ver, err := CheckVersion(context.Background(), bin)
		if err != nil || ver != "" {
			t.Fatalf("got ver=%q err=%v, want empty ver and nil", ver, err)
		}
	})

	t.Run("dev build without --add returns ErrAmqTooOld", func(t *testing.T) {
		bin := writeFakeAMQ(t, `
case "$*" in
  *--version*) echo "amq dev" ;;
  *init*--help*) echo "Usage: amq init --root DIR --agents LIST" ;;
esac`)
		_, err := CheckVersion(context.Background(), bin)
		if !errors.Is(err, ErrAmqTooOld) {
			t.Fatalf("got err=%v, want ErrAmqTooOld", err)
		}
	})

	t.Run("non-zero exit with version on stderr is not treated as ok or too old", func(t *testing.T) {
		bin := writeFakeAMQ(t, `
echo "error: corex requires amq >= 0.172.0" >&2
exit 1`)
		ver, err := CheckVersion(context.Background(), bin)
		if err == nil {
			t.Fatalf("expected error on non-zero exit, got ver=%q err=nil", ver)
		}
		if errors.Is(err, ErrAmqTooOld) {
			t.Fatalf("expected indeterminate probe error, got ErrAmqTooOld: %v", err)
		}
		if ver != "" {
			t.Fatalf("expected empty version on failed probe, got %q", ver)
		}
	})

	t.Run("non-zero exit with --add on stderr is not treated as ok or too old", func(t *testing.T) {
		bin := writeFakeAMQ(t, `
case "$*" in
  *--version*) echo "amq dev" ;;
  *init*--help*) echo "error: flag provided but not defined: --add" >&2; exit 2 ;;
esac`)
		ver, err := CheckVersion(context.Background(), bin)
		if err == nil {
			t.Fatalf("expected error on non-zero init --help exit, got ver=%q err=nil", ver)
		}
		if errors.Is(err, ErrAmqTooOld) {
			t.Fatalf("expected indeterminate probe error, got ErrAmqTooOld: %v", err)
		}
		if ver != "" {
			t.Fatalf("expected empty version on failed probe, got %q", ver)
		}
	})

	t.Run("empty clean init --help output is indeterminate", func(t *testing.T) {
		bin := writeFakeAMQ(t, `
case "$*" in
  *--version*) echo "amq dev" ;;
  *init*--help*) exit 0 ;;
esac`)
		_, err := CheckVersion(context.Background(), bin)
		if err == nil || errors.Is(err, ErrAmqTooOld) {
			t.Fatalf("got err=%v, want non-ErrAmqTooOld indeterminate error", err)
		}
	})

	t.Run("bounded by context timeout", func(t *testing.T) {
		bin := writeFakeAMQ(t, `sleep 10`)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := CheckVersion(ctx, bin)
		if err == nil {
			t.Fatal("expected timeout error, got nil")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("CheckVersion took %v, expected bounded timeout", elapsed)
		}
	})
}
