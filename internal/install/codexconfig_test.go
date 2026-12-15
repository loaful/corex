package install

import (
	"reflect"
	"strings"
	"testing"
)

func TestCodexValue(t *testing.T) {
	doc := map[string]any{
		"top": "value",
		"features": map[string]any{
			"daemon_auto_start": false,
		},
		"tools": map[string]any{
			"update_plan": map[string]any{
				"enabled": true,
			},
			"scalar": "not-a-table",
		},
		"not_a_table": 42,
	}

	tests := []struct {
		name   string
		doc    map[string]any
		path   []string
		want   any
		wantOK bool
	}{
		{
			name:   "top level key",
			doc:    doc,
			path:   []string{"top"},
			want:   "value",
			wantOK: true,
		},
		{
			name:   "two level key with false value",
			doc:    doc,
			path:   []string{"features", "daemon_auto_start"},
			want:   false,
			wantOK: true,
		},
		{
			name:   "three level key",
			doc:    doc,
			path:   []string{"tools", "update_plan", "enabled"},
			want:   true,
			wantOK: true,
		},
		{
			name:   "missing leaf key",
			doc:    doc,
			path:   []string{"features", "missing"},
			want:   nil,
			wantOK: false,
		},
		{
			name:   "missing intermediate key",
			doc:    doc,
			path:   []string{"missing", "leaf"},
			want:   nil,
			wantOK: false,
		},
		{
			name:   "non-map intermediate key at top level",
			doc:    doc,
			path:   []string{"not_a_table", "leaf"},
			want:   nil,
			wantOK: false,
		},
		{
			name:   "non-map intermediate key nested",
			doc:    doc,
			path:   []string{"tools", "scalar", "enabled"},
			want:   nil,
			wantOK: false,
		},
		{
			name:   "empty path",
			doc:    doc,
			path:   nil,
			want:   nil,
			wantOK: false,
		},
		{
			name:   "nil doc",
			doc:    nil,
			path:   []string{"features", "daemon_auto_start"},
			want:   nil,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := codexValue(tc.doc, tc.path...)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("codexValue(%v) = (%#v, %v), want (%#v, %v)", tc.path, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestStripCodexPath(t *testing.T) {
	t.Run("prunes empty parent tables bottom-up without mutating original", func(t *testing.T) {
		doc := map[string]any{
			"model": "gpt-5",
			"tools": map[string]any{
				"update_plan": map[string]any{
					"enabled": true,
				},
			},
		}

		got := stripCodexPath(doc, "tools", "update_plan", "enabled")
		want := map[string]any{"model": "gpt-5"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stripCodexPath = %#v, want %#v", got, want)
		}
		if v, ok := codexValue(doc, "tools", "update_plan", "enabled"); !ok || v != true {
			t.Fatalf("original doc was mutated: %#v", doc)
		}
	})

	t.Run("preserves sibling keys and non-empty parent tables", func(t *testing.T) {
		doc := map[string]any{
			"tools": map[string]any{
				"other": "keep",
				"update_plan": map[string]any{
					"enabled": true,
				},
			},
		}

		got := stripCodexPath(doc, "tools", "update_plan", "enabled")
		want := map[string]any{
			"tools": map[string]any{
				"other": "keep",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stripCodexPath = %#v, want %#v", got, want)
		}
	})

	t.Run("missing intermediate key returns cloned map unchanged", func(t *testing.T) {
		doc := map[string]any{"model": "gpt-5"}

		got := stripCodexPath(doc, "tools", "update_plan", "enabled")
		if !reflect.DeepEqual(got, doc) {
			t.Fatalf("stripCodexPath = %#v, want %#v", got, doc)
		}
		got["extra"] = true
		if _, exists := doc["extra"]; exists {
			t.Fatalf("returned map shares backing storage with original")
		}
	})

	t.Run("non-map intermediate key returns cloned map unchanged", func(t *testing.T) {
		doc := map[string]any{
			"tools": map[string]any{
				"update_plan": "scalar",
			},
		}

		got := stripCodexPath(doc, "tools", "update_plan", "enabled")
		if !reflect.DeepEqual(got, doc) {
			t.Fatalf("stripCodexPath = %#v, want %#v", got, doc)
		}
	})

	t.Run("empty path and nil doc", func(t *testing.T) {
		doc := map[string]any{"a": 1}
		if got := stripCodexPath(doc); !reflect.DeepEqual(got, doc) {
			t.Fatalf("stripCodexPath(doc) = %#v, want %#v", got, doc)
		}
		if got := stripCodexPath(nil, "a", "b"); got != nil {
			t.Fatalf("stripCodexPath(nil, ...) = %#v, want nil", got)
		}
	})
}

func TestCodexKeyEditCheck(t *testing.T) {
	check := codexKeyEditCheck(
		[]string{"tools", "update_plan", "enabled"},
		true,
		"the edit did not set tools.update_plan.enabled",
	)

	t.Run("valid edit creating nested table on empty doc", func(t *testing.T) {
		before := map[string]any{}
		text := "[tools.update_plan]\nenabled = true\n"
		if err := check(before, text); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("valid edit updating target while keeping siblings", func(t *testing.T) {
		before := map[string]any{
			"model": "gpt-5",
			"tools": map[string]any{
				"other": "keep",
				"update_plan": map[string]any{
					"enabled": false,
				},
			},
		}
		text := "model = \"gpt-5\"\n[tools]\nother = \"keep\"\n[tools.update_plan]\nenabled = true\n"
		if err := check(before, text); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("parse error", func(t *testing.T) {
		err := check(map[string]any{}, "[tools.update_plan\nenabled = true\n")
		if err == nil || !strings.HasPrefix(err.Error(), "the edit would not parse (") {
			t.Fatalf("got error %v, want prefix %q", err, "the edit would not parse (")
		}
	})

	t.Run("target value mismatch", func(t *testing.T) {
		err := check(map[string]any{}, "[tools.update_plan]\nenabled = false\n")
		if err == nil || err.Error() != "the edit did not set tools.update_plan.enabled" {
			t.Fatalf("got error %v, want %q", err, "the edit did not set tools.update_plan.enabled")
		}
	})

	t.Run("target missing", func(t *testing.T) {
		err := check(map[string]any{}, "model = \"gpt-5\"\n")
		if err == nil || err.Error() != "the edit did not set tools.update_plan.enabled" {
			t.Fatalf("got error %v, want %q", err, "the edit did not set tools.update_plan.enabled")
		}
	})

	t.Run("sibling mutation rejected", func(t *testing.T) {
		before := map[string]any{
			"model": "gpt-5",
		}
		text := "model = \"gpt-4\"\n[tools.update_plan]\nenabled = true\n"
		err := check(before, text)
		if err == nil || err.Error() != "the edit would change other settings" {
			t.Fatalf("got error %v, want %q", err, "the edit would change other settings")
		}
	})

	t.Run("non-comparable array value matches and mismatches without panic", func(t *testing.T) {
		arrayCheck := codexKeyEditCheck(
			[]string{"features", "flags"},
			[]any{"a", "b"},
			"the edit did not set features.flags",
		)
		if err := arrayCheck(map[string]any{}, "[features]\nflags = [\"a\", \"b\"]\n"); err != nil {
			t.Fatalf("unexpected error for matching array: %v", err)
		}
		err := arrayCheck(map[string]any{}, "[features]\nflags = [\"a\", \"c\"]\n")
		if err == nil || err.Error() != "the edit did not set features.flags" {
			t.Fatalf("got error %v, want %q", err, "the edit did not set features.flags")
		}
	})
}
