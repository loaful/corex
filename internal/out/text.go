package out

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

// orderedMap preserves JSON key order (struct field declaration order for
// structs, sorted key order for Go maps) while decoding values with
// json.Number so integers never render in scientific notation.
type orderedMap struct {
	keys []string
	vals map[string]any
}

func (m *orderedMap) get(k string) (any, bool) {
	v, ok := m.vals[k]
	return v, ok
}

func decodeOrdered(data any) (any, error) {
	b, err := marshalLine(data)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return readJSONValue(dec)
}

func readJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		m := &orderedMap{vals: map[string]any{}}
		for dec.More() {
			ktok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := ktok.(string)
			if !ok {
				return nil, fmt.Errorf("expected string key, got %T", ktok)
			}
			val, err := readJSONValue(dec)
			if err != nil {
				return nil, err
			}
			if _, exists := m.vals[key]; !exists {
				m.keys = append(m.keys, key)
			}
			m.vals[key] = val
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return m, nil
	case '[':
		var list []any
		for dec.More() {
			val, err := readJSONValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, val)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		if list == nil {
			list = []any{}
		}
		return list, nil
	default:
		return nil, fmt.Errorf("unexpected delimiter %q", delim)
	}
}

// renderText writes data as human-readable text without HTML escaping or ANSI
// colors, passing all rendered values through Visible. List payloads render as
// aligned tables (with empty-state and truncation footers) and object payloads
// render as aligned key-value blocks. When fieldOrder is non-empty, columns or
// keys follow that exact order.
func renderText(w io.Writer, data any, fieldOrder []string) error {
	val, err := decodeOrdered(data)
	if err != nil {
		return err
	}
	switch v := val.(type) {
	case nil:
		return nil
	case *orderedMap:
		if items, ok := listItems(v); ok {
			return renderListPayload(w, v, items, fieldOrder)
		}
		return renderObject(w, v, fieldOrder, 0)
	case []any:
		return renderSlice(w, v, fieldOrder, 0)
	default:
		_, err := fmt.Fprintln(w, Visible(formatScalar(v)))
		return err
	}
}

// listItems reports whether m is a list wrapper (holding an "items" slice, or
// a nil "items" alongside "total"/"truncated").
func listItems(m *orderedMap) ([]any, bool) {
	raw, ok := m.get("items")
	if !ok {
		return nil, false
	}
	if list, ok := raw.([]any); ok {
		return list, true
	}
	if raw == nil {
		_, hasTotal := m.get("total")
		_, hasTrunc := m.get("truncated")
		if hasTotal || hasTrunc {
			return []any{}, true
		}
	}
	return nil, false
}

func renderListPayload(w io.Writer, m *orderedMap, items []any, fieldOrder []string) error {
	dryRun, _ := m.vals["dry_run"].(bool)
	if len(items) == 0 {
		if dryRun {
			_, err := fmt.Fprintln(w, "No items (dry run).")
			return err
		}
		_, err := fmt.Fprintln(w, "No items.")
		return err
	}
	if err := renderSlice(w, items, fieldOrder, 0); err != nil {
		return err
	}
	if trunc, _ := m.vals["truncated"].(bool); trunc {
		var footer strings.Builder
		if total, ok := asInt(m.vals["total"]); ok && total > len(items) {
			fmt.Fprintf(&footer, "Showing %d of %d items (truncated)", len(items), total)
		} else {
			fmt.Fprintf(&footer, "Showing %d items (truncated)", len(items))
		}
		if cur, ok := m.vals["next_cursor"].(string); ok && cur != "" {
			fmt.Fprintf(&footer, "; next cursor: %s", Visible(cur))
		} else if nextSince, ok := asInt(m.vals["next_since"]); ok {
			fmt.Fprintf(&footer, "; next since: %d", nextSince)
		}
		if _, err := fmt.Fprintf(w, "\n%s\n", footer.String()); err != nil {
			return err
		}
	}
	if dryRun {
		if _, err := fmt.Fprintln(w, "\n(dry run)"); err != nil {
			return err
		}
	}
	return nil
}

func renderSlice(w io.Writer, items []any, fieldOrder []string, indent int) error {
	pad := strings.Repeat("  ", indent)
	if len(items) == 0 {
		_, err := fmt.Fprintf(w, "%sNo items.\n", pad)
		return err
	}
	if allObjects(items) {
		cols := tableColumns(items, fieldOrder)
		if len(cols) == 0 {
			_, err := fmt.Fprintf(w, "%sNo items.\n", pad)
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		hdr := make([]string, len(cols))
		for i, c := range cols {
			hdr[i] = Visible(strings.ToUpper(c))
		}
		fmt.Fprintf(tw, "%s%s\n", pad, strings.Join(hdr, "\t"))
		row := make([]string, len(cols))
		for _, it := range items {
			obj := it.(*orderedMap)
			for i, c := range cols {
				v, ok := obj.get(c)
				if !ok {
					row[i] = "-"
				} else {
					row[i] = formatCell(v)
				}
			}
			fmt.Fprintf(tw, "%s%s\n", pad, strings.Join(row, "\t"))
		}
		return tw.Flush()
	}
	for _, it := range items {
		if _, err := fmt.Fprintf(w, "%s%s\n", pad, formatCell(it)); err != nil {
			return err
		}
	}
	return nil
}

func renderObject(w io.Writer, m *orderedMap, fieldOrder []string, indent int) error {
	pad := strings.Repeat("  ", indent)
	keys := m.keys
	if len(fieldOrder) > 0 {
		keys = fieldOrder
	}
	if len(keys) == 0 {
		_, err := fmt.Fprintf(w, "%s(empty)\n", pad)
		return err
	}

	// Flush contiguous scalar runs through a shared tabwriter so sibling keys
	// align cleanly, while nested objects and object slices render as indented
	// blocks underneath their key.
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	dirty := false
	flush := func() error {
		if !dirty {
			return nil
		}
		dirty = false
		return tw.Flush()
	}

	for _, k := range keys {
		v, ok := m.get(k)
		if !ok {
			fmt.Fprintf(tw, "%s%s:\t-\n", pad, Visible(k))
			dirty = true
			continue
		}
		switch sub := v.(type) {
		case *orderedMap:
			if len(sub.keys) == 0 {
				fmt.Fprintf(tw, "%s%s:\t(none)\n", pad, Visible(k))
				dirty = true
				continue
			}
			if err := flush(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s%s:\n", pad, Visible(k)); err != nil {
				return err
			}
			if err := renderObject(w, sub, nil, indent+1); err != nil {
				return err
			}
		case []any:
			if len(sub) == 0 {
				fmt.Fprintf(tw, "%s%s:\t(none)\n", pad, Visible(k))
				dirty = true
				continue
			}
			if allObjects(sub) {
				if err := flush(); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "%s%s:\n", pad, Visible(k)); err != nil {
					return err
				}
				if err := renderSlice(w, sub, nil, indent+1); err != nil {
					return err
				}
				continue
			}
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, Visible(k), formatCell(sub))
			dirty = true
		default:
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, Visible(k), formatObjectScalar(v))
			dirty = true
		}
	}
	return flush()
}

func allObjects(items []any) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if _, ok := it.(*orderedMap); !ok {
			return false
		}
	}
	return true
}

func tableColumns(items []any, fieldOrder []string) []string {
	if len(fieldOrder) > 0 {
		return fieldOrder
	}
	var cols []string
	seen := map[string]bool{}
	for _, it := range items {
		obj := it.(*orderedMap)
		for _, k := range obj.keys {
			if !seen[k] {
				seen[k] = true
				cols = append(cols, k)
			}
		}
	}
	return cols
}

func formatScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(x)
	}
}

func formatObjectScalar(v any) string {
	s := formatScalar(v)
	if s == "" {
		return "-"
	}
	return sanitizeSingleLine(s)
}

// formatCell renders any value as a single-line table cell with no JSON braces
// and with control characters escaped via Visible.
func formatCell(v any) string {
	s := formatInline(v)
	if s == "" {
		return "-"
	}
	return sanitizeSingleLine(s)
}

func formatInline(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		if x == "" {
			return "-"
		}
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	case []any:
		if len(x) == 0 {
			return "-"
		}
		parts := make([]string, len(x))
		for i, elem := range x {
			parts[i] = formatInline(elem)
		}
		return strings.Join(parts, ", ")
	case *orderedMap:
		if len(x.keys) == 0 {
			return "-"
		}
		parts := make([]string, 0, len(x.keys))
		for _, k := range x.keys {
			parts = append(parts, k+"="+formatInline(x.vals[k]))
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(x)
	}
}

func sanitizeSingleLine(s string) string {
	v := Visible(s)
	v = strings.ReplaceAll(v, "\n", " ")
	v = strings.ReplaceAll(v, "\t", " ")
	return v
}

func asInt(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return int(i), true
}
