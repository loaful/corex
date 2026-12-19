package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A record written before the delegated bit was renamed carries it as
// "unattended": an identity and a policy decode it as delegated, and the next
// write rewrites them with only the "delegated" key. A record that has
// "delegated" is read by it alone, an explicit false included.
func TestDelegatedReadsTheLegacyKeyAndWritesOnlyTheNewOne(t *testing.T) {
	s := testStore(t)
	idPath := s.identityPath("claude-04")
	if err := os.MkdirAll(filepath.Dir(idPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// As the identities on disk before the rename read.
	if err := os.WriteFile(idPath, []byte(`{"handle":"claude-04","kind":"claude","role":"implementer","unattended":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	id, ok, err := s.IdentityOf("claude-04")
	if err != nil || !ok || !id.Delegated || id.Role != "implementer" {
		t.Fatalf("a legacy identity: %+v %v %v", id, ok, err)
	}
	all, err := s.Identities()
	if err != nil || len(all) != 1 || !all[0].Delegated {
		t.Fatalf("a legacy identity listed: %+v %v", all, err)
	}
	if err := s.PutIdentity(id); err != nil {
		t.Fatal(err)
	}
	keysOf(t, idPath, "delegated", "unattended")

	polPath := s.P.policyPath("session:old")
	if err := os.MkdirAll(filepath.Dir(polPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(polPath, []byte(`{"kind":"epic","session_id":"session:old","unattended":true,"created_at":"2026-11-15T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, ok, err := s.SessionPolicy("session:old")
	if err != nil || !ok || !p.Delegated {
		t.Fatalf("a legacy policy: %+v %v %v", p, ok, err)
	}
	if err := s.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	keysOf(t, polPath, "delegated", "unattended")

	for _, c := range []struct {
		raw  string
		want bool
	}{
		{`{"handle":"a","delegated":false,"unattended":true}`, false},
		{`{"handle":"a","delegated":true,"unattended":false}`, true},
		{`{"handle":"a","unattended":false}`, false},
		{`{"handle":"a"}`, false},
	} {
		var got Identity
		if err := json.Unmarshal([]byte(c.raw), &got); err != nil || got.Delegated != c.want || got.Handle != "a" {
			t.Errorf("%s decoded as %+v %v, want delegated %v", c.raw, got, err, c.want)
		}
	}
}

// keysOf fails unless the JSON object at path has key has and not hasNot.
func keysOf(t *testing.T, path, has, hasNot string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m[has]; !ok || strings.Contains(string(b), `"`+hasNot+`"`) {
		t.Errorf("%s: %s, want %q and no %q", filepath.Base(path), b, has, hasNot)
	}
}
