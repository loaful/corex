package out

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"text/tabwriter"
)

// RenderText formats arbitrary command data for a human reader without HTML
// escaping or raw JSON dumps. List payloads (objects with an "items" array, or
// top-level arrays) render as aligned tables with an empty-state message and
// truncation footer; object payloads render as aligned key-value blocks.
// When fields is non-empty, columns or keys follow that exact order.
func RenderText(w io.Writer, data any, fields []string) error {
	val, err := normalizeValue(data)
	if err != nil {
		return err
	}
	if val == nil {
		return nil
	}
	order := fields
	if len(order) == 0 {
		order = structFieldOrder(data)
	}
	switch v := val.(type) {
	case map[string]any:
		if items, ok := v["items"].([]any); ok {
			itemOrder := fields
			if len(itemOrder) == 0 {
				itemOrder = listItemFieldOrder(data)
			}
			return renderListPayload(w, v, items, itemOrder, len(fields) > 0)
		}
		return renderObject(w, v, order, 0)
	case []any:
		return renderSlice(w, v, order, 0)
	default:
		_, err := fmt.Fprintln(w, formatScalar(v))
		return err
	}
}

func normalizeValue(data any) (any, error) {
	if data == nil {
		return nil, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(&buf)
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	return val, nil
}

func renderListPayload(w io.Writer, wrapper map[string]any, items []any, fields []string, explicitFields bool) error {
	dryRun, _ := wrapper["dry_run"].(bool)
	if len(items) == 0 {
		if dryRun {
			_, err := fmt.Fprintln(w, "No items (dry run).")
			return err
		}
		_, err := fmt.Fprintln(w, "No items.")
		return err
	}
	if err := renderSlice(w, items, fields, 0); err != nil {
		return err
	}
	if truncated, _ := wrapper["truncated"].(bool); truncated {
		footer := truncationFooter(len(items), wrapper)
		if _, err := fmt.Fprintf(w, "\n%s\n", footer); err != nil {
			return err
		}
	}
	if !explicitFields && dryRun {
		if _, err := fmt.Fprintln(w, "\n(dry run)"); err != nil {
			return err
		}
	}
	return nil
}

func truncationFooter(shown int, wrapper map[string]any) string {
	total, hasTotal := asInt(wrapper["total"])
	cursor, _ := wrapper["next_cursor"].(string)
	nextSince, hasNextSince := asInt64(wrapper["next_since"])
	var b strings.Builder
	if hasTotal && total > shown {
		fmt.Fprintf(&b, "Showing %d of %d items (truncated", shown, total)
	} else {
		fmt.Fprintf(&b, "Showing %d items (truncated", shown)
	}
	switch {
	case cursor != "":
		fmt.Fprintf(&b, "; use --cursor %s", Visible(cursor))
	case hasNextSince && nextSince > 0:
		fmt.Fprintf(&b, "; use --since %d", nextSince)
	}
	b.WriteString(").")
	return b.String()
}

func renderSlice(w io.Writer, items []any, fields []string, indent int) error {
	if len(items) == 0 {
		_, err := fmt.Fprintf(w, "%sNo items.\n", strings.Repeat(" ", indent))
		return err
	}
	if allObjects(items) {
		cols := tableColumns(items, fields)
		if len(cols) == 0 {
			_, err := fmt.Fprintf(w, "%sNo items.\n", strings.Repeat(" ", indent))
			return err
		}
		return renderTable(w, items, cols, indent)
	}
	pad := strings.Repeat(" ", indent)
	for _, it := range items {
		if _, err := fmt.Fprintf(w, "%s%s\n", pad, formatInline(it)); err != nil {
			return err
		}
	}
	return nil
}

func renderTable(w io.Writer, items []any, cols []string, indent int) error {
	pad := strings.Repeat(" ", indent)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	headers := make([]string, len(cols))
	for i, c := range cols {
		headers[i] = strings.ToUpper(Visible(c))
	}
	fmt.Fprintf(tw, "%s%s\n", pad, strings.Join(headers, "\t"))
	row := make([]string, len(cols))
	for _, it := range items {
		obj, _ := it.(map[string]any)
		for i, c := range cols {
			row[i] = formatCell(obj[c])
		}
		fmt.Fprintf(tw, "%s%s\n", pad, strings.Join(row, "\t"))
	}
	return tw.Flush()
}

func renderObject(w io.Writer, obj map[string]any, order []string, indent int) error {
	keys := orderedKeys(obj, order)
	if len(keys) == 0 {
		_, err := fmt.Fprintf(w, "%s(empty)\n", strings.Repeat(" ", indent))
		return err
	}
	pad := strings.Repeat(" ", indent)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	flushed := true
	flush := func() error {
		if !flushed {
			flushed = true
			return tw.Flush()
		}
		return nil
	}
	for _, k := range keys {
		v := obj[k]
		label := Visible(k)
		switch sub := v.(type) {
		case map[string]any:
			if len(sub) == 0 {
				fmt.Fprintf(tw, "%s%s:\t-\n", pad, label)
				flushed = false
				continue
			}
			if err := flush(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s%s:\n", pad, label); err != nil {
				return err
			}
			if err := renderObject(w, sub, nil, indent+2); err != nil {
				return err
			}
		case []any:
			if len(sub) == 0 {
				fmt.Fprintf(tw, "%s%s:\t-\n", pad, label)
				flushed = false
				continue
			}
			if allObjects(sub) {
				if err := flush(); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "%s%s:\n", pad, label); err != nil {
					return err
				}
				if err := renderSlice(w, sub, nil, indent+2); err != nil {
					return err
				}
				continue
			}
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, label, formatInline(sub))
			flushed = false
		case string:
			if strings.Contains(sub, "\n") {
				if err := flush(); err != nil {
					return err
				}
				if _, err := fmt.Fprintf(w, "%s%s:\n", pad, label); err != nil {
					return err
				}
				for _, ln := range strings.Split(strings.TrimRight(Visible(sub), "\n"), "\n") {
					if _, err := fmt.Fprintf(w, "%s  %s\n", pad, ln); err != nil {
						return err
					}
				}
				continue
			}
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, label, formatCell(sub))
			flushed = false
		default:
			fmt.Fprintf(tw, "%s%s:\t%s\n", pad, label, formatCell(v))
			flushed = false
		}
	}
	return flush()
}

func allObjects(items []any) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if _, ok := it.(map[string]any); !ok {
			return false
		}
	}
	return true
}

func tableColumns(items []any, preferred []string) []string {
	if len(preferred) > 0 {
		out := make([]string, 0, len(preferred))
		seen := make(map[string]bool, len(preferred))
		for _, k := range preferred {
			if k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
		return out
	}
	seen := map[string]bool{}
	var cols []string
	for _, it := range items {
		obj, _ := it.(map[string]any)
		for k := range obj {
			if !seen[k] {
				seen[k] = true
				cols = append(cols, k)
			}
		}
	}
	sort.Strings(cols)
	return cols
}

func orderedKeys(obj map[string]any, preferred []string) []string {
	if len(preferred) > 0 {
		seen := make(map[string]bool, len(preferred))
		var out []string
		for _, k := range preferred {
			if _, ok := obj[k]; ok && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
		// Keep any remaining keys if preferred came from struct reflection
		// rather than an explicit projection (which already filtered obj).
		var rest []string
		for k := range obj {
			if !seen[k] {
				rest = append(rest, k)
			}
		}
		sort.Strings(rest)
		return append(out, rest...)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		if x == "" {
			return "-"
		}
		return Visible(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case json.Number:
		return x.String()
	default:
		return Visible(fmt.Sprint(x))
	}
}

func formatCell(v any) string {
	s := formatInline(v)
	if s == "" {
		return "-"
	}
	return singleLine(s)
}

func formatInline(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		if x == "" {
			return "-"
		}
		return Visible(x)
	case bool, json.Number:
		return formatScalar(x)
	case []any:
		if len(x) == 0 {
			return "-"
		}
		parts := make([]string, 0, len(x))
		for _, el := range x {
			parts = append(parts, singleLine(formatInline(el)))
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		if len(x) == 0 {
			return "-"
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", Visible(k), singleLine(formatInline(x[k]))))
		}
		return strings.Join(parts, ", ")
	default:
		return Visible(fmt.Sprint(x))
	}
}

func singleLine(s string) string {
	if !strings.ContainsAny(s, "\n\r\t") {
		return s
	}
	r := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")
	return r.Replace(s)
}

func asInt(v any) (int, bool) {
	n, ok := asInt64(v)
	return int(n), ok
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

// structFieldOrder extracts JSON field names in declaration order when data is
// a struct (or pointer to struct), so generic rendering preserves natural order.
func structFieldOrder(data any) []string {
	if data == nil {
		return nil
	}
	t := derefType(reflect.TypeOf(data))
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	var names []string
	collectStructFields(t, &names, map[reflect.Type]bool{})
	return names
}

// listItemFieldOrder extracts JSON field names in declaration order for the
// element struct of a list wrapper's `items` field.
func listItemFieldOrder(data any) []string {
	if data == nil {
		return nil
	}
	t := derefType(reflect.TypeOf(data))
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	return listItemFieldOrderType(t, map[reflect.Type]bool{})
}

func listItemFieldOrderType(t reflect.Type, seen map[reflect.Type]bool) []string {
	if seen[t] {
		return nil
	}
	seen[t] = true
	defer delete(seen, t)
	for i := range t.NumField() {
		f := t.Field(i)
		name, inlineType, skip := jsonTagInfo(f)
		if skip {
			continue
		}
		if inlineType != nil {
			if cols := listItemFieldOrderType(inlineType, seen); len(cols) > 0 {
				return cols
			}
			continue
		}
		if name != "items" {
			continue
		}
		ft := derefType(f.Type)
		if ft != nil && (ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array) {
			elem := derefType(ft.Elem())
			if elem != nil && elem.Kind() == reflect.Struct {
				var names []string
				collectStructFields(elem, &names, map[reflect.Type]bool{})
				return names
			}
		}
	}
	return nil
}

func collectStructFields(t reflect.Type, out *[]string, seen map[reflect.Type]bool) {
	if seen[t] {
		return
	}
	seen[t] = true
	defer delete(seen, t)
	for i := range t.NumField() {
		f := t.Field(i)
		name, inlineType, skip := jsonTagInfo(f)
		if skip {
			continue
		}
		if inlineType != nil {
			collectStructFields(inlineType, out, seen)
			continue
		}
		*out = append(*out, name)
	}
}

// jsonTagInfo interprets a struct field's json tag using encoding/json rules:
// json:"-" is always skipped, anonymous structs with an explicit JSON name are
// kept as named fields rather than flattened, and only untagged anonymous
// structs (or pointers to structs) are inlined.
func jsonTagInfo(f reflect.StructField) (name string, inlineType reflect.Type, skip bool) {
	isUnexported := !f.IsExported()
	ft := f.Type
	if f.Anonymous && ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	if f.Anonymous {
		if isUnexported && ft.Kind() != reflect.Struct {
			return "", nil, true
		}
	} else if isUnexported {
		return "", nil, true
	}

	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", nil, true
	}
	tagName, _, _ := strings.Cut(tag, ",")
	if tagName == "" && f.Anonymous && ft.Kind() == reflect.Struct {
		return "", ft, false
	}
	if isUnexported {
		return "", nil, true
	}
	if tagName == "" {
		tagName = f.Name
	}
	return tagName, nil, false
}

func derefType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}
