package core

import (
	"errors"
	"path/filepath"
)

// ConfigDir is the adapter's config directory: $XDG_CONFIG_HOME/corex, else
// $HOME/.config/corex. It holds what the user configured and must survive an
// upgrade that wipes the state directory: config.toml, crews/, and the
// folder-trust book.
func ConfigDir(getenv func(string) string) (string, error) {
	if base := getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "corex"), nil
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".config", "corex"), nil
	}
	return "", errors.New("neither XDG_CONFIG_HOME nor HOME is set")
}
