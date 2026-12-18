package install

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/loaful/corex/internal/core"
)

// The hooks a harness runs are whatever `install setup` last wrote, while
// the binary they run changes with every upgrade (Homebrew keeps the path).
// So that the two never drift apart silently, setup records the digest of
// the hook set it installed for each harness (store.Paths.StampHooks), and
// each SessionStart compares it with the digest of the set the running
// binary would install (HookDigest): another digest, or none recorded,
// means setup has not run since an upgrade changed the hooks.

// digestSelf stands for the binary's path, which the digest leaves out:
// moving the binary changes no hook's shape.
const digestSelf = "/corex"

// HookDigest is the digest of the hook set this binary installs for kind:
// each hook's event, command, and timeout (for Pi its extension's source),
// with the binary's path left out.
func HookDigest(kind core.Kind) string {
	h := sha256.New()
	fmt.Fprintf(h, "corex hooks for %s\n", kind)
	switch kind {
	case core.Pi:
		h.Write([]byte(piExtension(digestSelf)))
	case core.Agy:
		for _, ev := range agyHookEvents {
			fmt.Fprintf(h, "%s\t%s\t%d\n", ev.Name, hookCommand(digestSelf, ev.Event, kind), ev.Timeout)
		}
	default:
		for _, ev := range hookEventsFor(kind) {
			fmt.Fprintf(h, "%s\t%s\t%d\n", ev.Name, hookCommand(digestSelf, ev.Event, kind), ev.Timeout)
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// HookDigests is HookDigest for each agent setup installed hooks for, by
// kind, skipping the items setup could not bring current (a conflict).
func HookDigests(agents []Agent, items []Item) map[string]string {
	out := map[string]string{}
	for _, a := range agents {
		current := false
		for _, it := range items {
			if it.Agent == a.Name && it.Kind == "hook" && it.Path == a.HookFile {
				current = it.Change == "created" || it.Change == "updated" || it.Change == "unchanged"
			}
		}
		if current {
			out[string(a.Kind)] = HookDigest(a.Kind)
		}
	}
	return out
}
