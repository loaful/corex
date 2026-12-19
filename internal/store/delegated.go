package store

import "encoding/json"

// The delegated bit of the records an agent's lane persists in (Identity,
// SessionPolicy, and the per-UID agent registry's entries) was written under
// the key "unattended" before it was named "delegated". Every write emits
// only "delegated"; a read takes "delegated" when the record has it and
// falls back to "unattended" only when it does not, so a record written
// before the rename keeps its bit (an Epic member parked then and revived
// now stays delegated), and the next write rewrites it under the new key.

// legacyDelegatedKey is the key the delegated bit was written under before.
const legacyDelegatedKey = "unattended"

// DecodeDelegated sets *dst from b's legacy key when b, a JSON object
// already decoded into the record dst belongs to, has no "delegated" key.
func DecodeDelegated(b []byte, dst *bool) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	if _, ok := keys["delegated"]; ok {
		return nil
	}
	raw, ok := keys[legacyDelegatedKey]
	if !ok {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
