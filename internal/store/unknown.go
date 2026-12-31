package store

import (
	"encoding/json"
	"encoding/json/jsontext"
)

// Processes of two versions share the state directory: a session watcher
// outlives an upgrade and goes on rewriting the records of its agents. So
// every agent or session record that is read, changed, and written back has a
// field Unknown: the members this corex has no field for, as a later one
// wrote them. It is embedded, so a write returns what the read did not know.
//
// A record made anew starts without: a new lease of a handle takes nothing
// from the one before it, nor a new report from the hand-back it replaces. A value that names something and is compared whole
// (Place, Incarnation, core.SessionKey, core.Project) has none either: a later
// corex adds beside such a value, not inside it.

// RetiredDelegated reports whether u, a record's Unknown, carries the bit an
// earlier version wrote as "delegated" (or under its older name
// "unattended") set true: the record was made in the execution plane. This
// version keeps no such field, and a record an earlier version marked this
// way never becomes the Operator's: it is read here and never written anew.
func RetiredDelegated(u jsontext.Value) bool {
	if len(u) == 0 {
		return false
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(u, &members); err != nil {
		return false
	}
	for _, k := range []string{"delegated", "unattended"} {
		var bit bool
		if raw, ok := members[k]; ok && json.Unmarshal(raw, &bit) == nil && bit {
			return true
		}
	}
	return false
}

// dropUnknown removes the member name from u, a record's Unknown.
func dropUnknown(u *jsontext.Value, name string) error {
	if len(*u) == 0 {
		return nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(*u, &members); err != nil {
		return err
	}
	if _, ok := members[name]; !ok {
		return nil
	}
	delete(members, name)
	if len(members) == 0 {
		*u = nil
		return nil
	}
	b, err := json.Marshal(members)
	*u = b
	return err
}
