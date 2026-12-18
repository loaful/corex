package out

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode/utf8"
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
func renderText(w io.Writer, data any, fieldOrder []string, width int) error {
	val, err := decodeOrdered(data)
	if err != nil {
		return err
	}
	switch v := val.(type) {
	case nil:
		return nil
	case *orderedMap:
		if items, ok := listItems(v); ok {
			return renderListPayload(w, v, items, fieldOrder, width)
		}
		return renderObject(w, v, fieldOrder, 0)
	case []any:
		return renderSlice(w, v, fieldOrder, 0, width)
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

// listMeta are the list wrapper's own keys: the table and its footer show
// them. Every other wrapper key (hub list's config, hub inbox's hub) prints
// after the table, so a list never hides the metadata around its items.
var listMeta = map[string]bool{"items": true, "total": true, "truncated": true, "next_cursor": true, "next_since": true, "dry_run": true}

func renderListPayload(w io.Writer, m *orderedMap, items []any, fieldOrder []string, width int) error {
	dryRun, _ := m.vals["dry_run"].(bool)
	switch {
	case len(items) == 0 && dryRun:
		if _, err := fmt.Fprintln(w, "No items (dry run)."); err != nil {
			return err
		}
	case len(items) == 0:
		if _, err := fmt.Fprintln(w, "No items."); err != nil {
			return err
		}
	default:
		if err := renderSlice(w, items, fieldOrder, 0, width); err != nil {
			return err
		}
	}
	// --fields projects the items only (cli.Project): the wrapper's other
	// keys follow whether or not it was given.
	rest := &orderedMap{vals: m.vals}
	for _, k := range m.keys {
		if !listMeta[k] {
			rest.keys = append(rest.keys, k)
		}
	}
	if len(rest.keys) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if err := renderObject(w, rest, nil, 0); err != nil {
			return err
		}
	}
	if footer := listFooter(m, len(items)); footer != "" {
		if _, err := fmt.Fprintf(w, "\n%s\n", footer); err != nil {
			return err
		}
	}
	if dryRun && len(items) > 0 {
		if _, err := fmt.Fprintln(w, "\n(dry run)"); err != nil {
			return err
		}
	}
	return nil
}

// listFooter is the truncation note and the page's cursor. The cursor shows
// whether or not the page was truncated: hub inbox's next_since on its last
// page is the --since a poll reuses.
func listFooter(m *orderedMap, shown int) string {
	trunc, _ := m.vals["truncated"].(bool)
	total, ok := asInt(m.vals["total"])
	if !ok {
		total = -1
	}
	cur, _ := m.vals["next_cursor"].(string)
	if cur == "" {
		if since, ok := asInt(m.vals["next_since"]); ok {
			return joinFooter(ListFooter(shown, total, trunc, ""), fmt.Sprintf("next since: %d", since))
		}
	}
	return ListFooter(shown, total, trunc, cur)
}

// ListFooter is the line every list prints under its items in text: how
// many of how many it shows when the page was truncated (total < 0 when
// unknown), and the cursor of the next page; "" when there is neither. A
// command that renders its own list table prints it the same way.
func ListFooter(shown, total int, truncated bool, nextCursor string) string {
	var parts []string
	if truncated {
		if total > shown {
			parts = append(parts, fmt.Sprintf("Showing %d of %d items (truncated)", shown, total))
		} else {
			parts = append(parts, fmt.Sprintf("Showing %d items (truncated)", shown))
		}
	}
	if nextCursor != "" {
		parts = append(parts, "next cursor: "+sanitizeSingleLine(nextCursor))
	}
	return strings.Join(parts, "; ")
}

func joinFooter(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func renderSlice(w io.Writer, items []any, fieldOrder []string, indent, width int) error {
	pad := strings.Repeat("  ", indent)
	if len(items) == 0 {
		_, err := fmt.Fprintf(w, "%sNo items.\n", pad)
		return err
	}
	if allObjects(items) && anyMultiLine(items, fieldOrder) {
		// A table cell holds one line: items with a multi-line value (a hand-
		// back's body, a mail's) print as key-value blocks instead, so their
		// lines survive.
		for i, it := range items {
			if i > 0 {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
			if err := renderObject(w, it.(*orderedMap), fieldOrder, indent); err != nil {
				return err
			}
		}
		return nil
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
					row[i] = cutCell(formatCell(v), width)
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
				if err := renderSlice(w, sub, nil, indent+1, 0); err != nil {
					return err
				}
				continue
			}
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, Visible(k), formatCell(sub))
			dirty = true
		case string:
			if !strings.Contains(sub, "\n") {
				fmt.Fprintf(tw, "%s%s:\t%s\n", pad, Visible(k), formatObjectScalar(v))
				dirty = true
				continue
			}
			// A multi-line value (a body, a note) keeps its lines, indented
			// under its key.
			if err := flush(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s%s:\n", pad, Visible(k)); err != nil {
				return err
			}
			for _, ln := range strings.Split(strings.TrimRight(sub, "\n"), "\n") {
				if _, err := fmt.Fprintf(w, "%s  %s\n", pad, sanitizeSingleLine(ln)); err != nil {
					return err
				}
			}
		default:
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, Visible(k), formatObjectScalar(v))
			dirty = true
		}
	}
	return flush()
}

// anyMultiLine reports whether an item holds a string of several lines at
// its top level, among the fields fieldOrder shows when it names them: a
// field the table leaves out cannot need the key-value layout.
func anyMultiLine(items []any, fieldOrder []string) bool {
	for _, it := range items {
		m := it.(*orderedMap)
		for k, v := range m.vals {
			if len(fieldOrder) > 0 && !slices.Contains(fieldOrder, k) {
				continue
			}
			if s, ok := v.(string); ok && strings.Contains(strings.TrimRight(s, "\n"), "\n") {
				return true
			}
		}
	}
	return false
}

// cutCell is s cut to width runes, its last one "…"; width 0 keeps it.
func cutCell(s string, width int) string {
	if width <= 0 || utf8.RuneCountInString(s) <= width {
		return s
	}
	r := []rune(s)
	return string(r[:width-1]) + "…"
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
