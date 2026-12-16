package core

import (
	"path/filepath"
	"testing"
)

func TestConfigDir(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"XDG_CONFIG_HOME": "/xdg", "HOME": "/home"}, filepath.Join("/xdg", "corex")},
		{map[string]string{"HOME": "/home"}, filepath.Join("/home", ".config", "corex")},
	} {
		if got, err := ConfigDir(env(c.env)); err != nil || got != c.want {
			t.Errorf("ConfigDir(%v) = %q, %v; want %q", c.env, got, err, c.want)
		}
	}
	if got, err := ConfigDir(env(nil)); err == nil {
		t.Errorf("ConfigDir with neither variable = %q, want an error", got)
	}
}
