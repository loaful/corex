package amq

import (
	"errors"
	"testing"
)

func TestCheckVersion(t *testing.T) {
	for _, c := range []struct {
		printed, want string
		tooOld, bad   bool
	}{
		{printed: "0.272.0", want: "0.272.0"},
		{printed: "0.172.0\n", want: "0.172.0"},
		{printed: "v1.0.0-rc.1", want: "1.0.0"},
		{printed: "0.171.9", want: "0.171.9", tooOld: true},
		{printed: "0.99.0", want: "0.99.0", tooOld: true},
		{printed: "dev", bad: true},
		{printed: "", bad: true},
		{printed: "amq version 0.272.0", bad: true},
	} {
		got, err := checkVersion(c.printed)
		switch {
		case c.bad:
			if err == nil || errors.Is(err, ErrAmqTooOld) {
				t.Errorf("checkVersion(%q) = %q, %v; want a non-too-old error", c.printed, got, err)
			}
		case c.tooOld:
			if !errors.Is(err, ErrAmqTooOld) || got != c.want {
				t.Errorf("checkVersion(%q) = %q, %v; want %q too old", c.printed, got, err, c.want)
			}
		default:
			if err != nil || got != c.want {
				t.Errorf("checkVersion(%q) = %q, %v; want %q", c.printed, got, err, c.want)
			}
		}
	}
}
