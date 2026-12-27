package amq

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCheckVersion(t *testing.T) {
	if MinVersion != "0.202.0" {
		t.Fatalf("MinVersion = %q, want 0.202.0", MinVersion)
	}
	for _, c := range []struct {
		printed, want string
		tooOld, bad   bool
	}{
		{printed: "0.272.0", want: "0.272.0"},
		{printed: "0.202.0\n", want: "0.202.0"},
		{printed: "v1.0.0-rc.1", want: "1.0.0"},
		{printed: "0.201.9", want: "0.201.9", tooOld: true},
		{printed: "0.172.0", want: "0.172.0", tooOld: true},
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
				continue
			}
			if !strings.Contains(err.Error(), MinVersion) {
				t.Errorf("checkVersion(%q) error %q does not name MinVersion %s", c.printed, err, MinVersion)
			}
		default:
			if err != nil || got != c.want {
				t.Errorf("checkVersion(%q) = %q, %v; want %q", c.printed, got, err, c.want)
			}
		}
	}
}

// The version corex says it was tested with is no older than the one the full
// suite installs, and the README names the same one.
func TestTestedVersionFollowsTheFullSuite(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	m := regexp.MustCompile(`(?m)^version=(\S+)$`).FindStringSubmatch(read("scripts/install-amq.sh"))
	if m == nil {
		t.Fatal("scripts/install-amq.sh names no version")
	}
	if NewerThanTested(m[1]) {
		t.Errorf("the full suite runs on amq %s, newer than TestedVersion %s", m[1], TestedVersion)
	}
	if readme := read("README.md"); !strings.Contains(readme, "(tested through "+TestedVersion+";") || !strings.Contains(readme, "an amq newer than "+TestedVersion+" ") {
		t.Errorf("the README does not name TestedVersion %s twice", TestedVersion)
	}
}

func TestNewerThanTested(t *testing.T) {
	if TestedVersion != "0.302.0" {
		t.Fatalf("TestedVersion = %q, want 0.302.0", TestedVersion)
	}
	for _, c := range []struct {
		version string
		want    bool
	}{
		{"0.172.0", false},
		{"0.202.0", false},
		{"0.272.0", false},
		{"0.279.0", false},
		{"0.302.0", false},
		{"v0.302.0-rc.1", false},
		{"0.302.1", true},
		{"0.303.0", true},
		{"1.0.0", true},
		{"v0.303.0+build", true},
		{"", false},
		{"dev", false},
		{"amq version 0.303.0", false},
	} {
		if got := NewerThanTested(c.version); got != c.want {
			t.Errorf("NewerThanTested(%q) = %v, want %v", c.version, got, c.want)
		}
	}
}
