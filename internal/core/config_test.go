package core

import (
	"path/filepath"
	"testing"
)

func TestConfigDir(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	got, err := ConfigDir("/fallback", env(map[string]string{"XDG_CONFIG_HOME": "/xdg", "HOME": "/home"}))
	if err != nil || got != filepath.Join("/xdg", "corex") {
		t.Fatalf("with XDG_CONFIG_HOME: got %q err %v", got, err)
	}

	got, err = ConfigDir("/fallback", env(map[string]string{"HOME": "/home"}))
	if err != nil || got != filepath.Join("/home", ".config", "corex") {
		t.Fatalf("with HOME: got %q err %v", got, err)
	}

	got, err = ConfigDir("/fallback", nil)
	if err != nil || got != filepath.Join("/fallback", ".config", "corex") {
		t.Fatalf("with nil getenv and home: got %q err %v", got, err)
	}

	if _, err := ConfigDir("", env(map[string]string{})); err == nil {
		t.Fatal("expected error when neither XDG_CONFIG_HOME nor HOME is set")
	}
}
