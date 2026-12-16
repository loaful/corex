package store

import (
	"os"
	"path/filepath"
	"testing"
)

// install setup stamps the state directory whatever it holds (a fresh
// install's first trust grant writes logs/trust.log before anything else),
// keeps a stamp of another version, and a read never writes one.
func TestStateStamp(t *testing.T) {
	p := Paths{Home: filepath.Join(t.TempDir(), "state")}
	read := func() StateStamp {
		t.Helper()
		st, err := p.ReadStateStamp()
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := read(); st.Status != StampAbsent {
		t.Fatalf("no directory: %+v", st)
	}
	if err := os.MkdirAll(p.Logs(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Logs(), "trust.log"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := read(); st.Status != StampUnstamped {
		t.Fatalf("state without a stamp: %+v", st)
	}
	if st := read(); st.Status != StampUnstamped {
		t.Fatalf("a read stamped the directory: %+v", st)
	}
	st, err := p.StampState()
	if err != nil || st.Status != StampCurrent || st.Version != StateVersion {
		t.Fatalf("StampState = %+v, %v", st, err)
	}
	if st := read(); st.Status != StampCurrent {
		t.Fatalf("after the stamp: %+v", st)
	}
	if err := os.WriteFile(p.stateStamp(), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := p.StampState(); err != nil || st.Status != StampOther || st.Version != 99 {
		t.Fatalf("StampState over another version = %+v, %v", st, err)
	}
	if b, _ := os.ReadFile(p.stateStamp()); string(b) != `{"version":99}` {
		t.Fatalf("another version's stamp was overwritten: %s", b)
	}
	if err := os.WriteFile(p.stateStamp(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := read(); st.Status != StampOther {
		t.Fatalf("undecodable stamp: %+v", st)
	}
}
