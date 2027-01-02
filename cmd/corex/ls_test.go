package main

import (
	"slices"
	"strings"
	"testing"
)

// Every command that lists is the same command under `ls` as under `list`, one
// added later too: the same output and exit status, its help, its refusals, and
// its schema included. Help and schema go on naming `list` alone.
func TestEveryListAnswersToLs(t *testing.T) {
	isolate(t)
	stubTools(t)
	lists := 0
	for _, cmd := range registry().Commands {
		n := len(cmd.Path) - 1
		if cmd.Path[n] != "list" {
			continue
		}
		lists++
		group := cmd.Path[:n]
		for _, c := range []struct{ before, after []string }{
			{nil, nil},
			{nil, []string{"--text"}},
			{nil, []string{"--help"}},
			{nil, []string{"--no-such-flag"}},
			{[]string{"help"}, nil},
			{[]string{"schema"}, nil},
		} {
			list, ls := slices.Concat(c.before, group, []string{"list"}, c.after), slices.Concat(c.before, group, []string{"ls"}, c.after)
			if want, got := invoke(t, "", list...), invoke(t, "", ls...); got != want {
				t.Errorf("corex %s:\n%+v\ncorex %s:\n%+v", strings.Join(ls, " "), got, strings.Join(list, " "), want)
			}
		}
		if help := invoke(t, "", slices.Concat(group, []string{"--help"})...).stdout; strings.Contains(help, " ls ") {
			t.Errorf("the help of %s names ls:\n%s", strings.Join(group, " "), help)
		}
	}
	if lists < 10 {
		t.Errorf("%d commands end in list", lists)
	}
}
