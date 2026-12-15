package core

import (
	"errors"
	"path/filepath"
)

// ConfigDir resolves the adapter's persistent user config directory:
// $XDG_CONFIG_HOME/corex when XDG_CONFIG_HOME is set, else <home>/.config/corex
// (taking home from getenv("HOME") when set, otherwise the home argument).
func ConfigDir(home string, getenv func(string) string) (string, error) {
	if getenv != nil {
		if base := getenv("XDG_CONFIG_HOME"); base != "" {
			return filepath.Join(base, "corex"), nil
		}
		if h := getenv("HOME"); h != "" {
			home = h
		}
	}
	if home == "" {
		return "", errors.New("neither XDG_CONFIG_HOME nor HOME is set")
	}
	return filepath.Join(home, ".config", "corex"), nil
}
