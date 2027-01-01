package main

import (
	"testing"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
)

// TestEveryOperatorCommandMapsToOneCapability: every command the Operator's
// gate admits names exactly one capability of the closed set Authorize
// decides, every capability is some command's, and no entry names a command
// the gate does not admit (§4.1 boundary 3, §5.5: the table is the whole of
// it, not a second ACL beside the commands).
func TestEveryOperatorCommandMapsToOneCapability(t *testing.T) {
	known := map[app.Cap]bool{}
	for _, c := range app.Caps() {
		known[c] = true
	}
	used := map[app.Cap][]string{}
	gated := map[string]bool{}
	for _, c := range registry().Commands {
		if c.Guard != cli.GuardOperator {
			continue
		}
		gated[c.Name()] = true
		cap, ok := commandCaps[c.Name()]
		if !ok {
			t.Errorf("corex %s: the Operator's gate admits it, and no capability names what it does", c.Name())
			continue
		}
		if !known[cap] {
			t.Errorf("corex %s: capability %q is not one Authorize decides", c.Name(), cap)
		}
		used[cap] = append(used[cap], c.Name())
	}
	for _, cap := range app.Caps() {
		if len(used[cap]) == 0 {
			t.Errorf("capability %q names no command", cap)
		}
	}
	for name := range commandCaps {
		if !gated[name] {
			t.Errorf("commandCaps names %q, which is no command the Operator's gate admits", name)
		}
	}
}
