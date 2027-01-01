package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// record is what the adapter keeps of the agent called name: its identity,
// with the fields of its lease while it runs, else of its last placement
// (which carries departed_at).
func (w *world) record(name string) map[string]any {
	w.t.Helper()
	h := w.handleOf(name)
	read := func(dir string) (map[string]any, bool) {
		b, err := os.ReadFile(filepath.Join(w.home, dir, h+".json"))
		if os.IsNotExist(err) {
			return nil, false
		}
		if err != nil {
			w.t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			w.t.Fatal(err)
		}
		return m, true
	}
	r, _ := read("identities")
	place, live := read("leases")
	if !live {
		place, _ = r["last_placement"].(map[string]any)
	}
	for k, v := range place {
		r[k] = v
	}
	return r
}
