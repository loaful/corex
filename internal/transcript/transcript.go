// Package transcript reads the end of an agent's own conversation record,
// as its harness writes it, into core.Rows. Nothing here interprets text:
// only the harness's own fields (an error flag, a tool call id, a
// timestamp) are read, so the main agent can judge the rows itself.
// LastUsed reads, from the same files, the settings a conversation ran on.
//
// Each path is under its harness's directory (core.Dirs), which honors the
// override variables: Claude Code <CLAUDE_CONFIG_DIR or ~/.claude>/projects/
// <slug>/<session>.jsonl. Codex <CODEX_HOME or ~/.codex>/sessions/YYYY/MM/DD/
// rollout-<ts>-<thread>.jsonl. pi <PI_CODING_AGENT_DIR or ~/.pi/agent>/
// sessions/<slug>/<ts>_<session>.jsonl. Antigravity
// ~/.gemini/antigravity-cli/conversations/<conversation>.db, read with the
// sqlite3 command.
package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/core"
)

// tailBytes bounds how much of a file is read: the last rows only.
const tailBytes = 512 * 1024

// Read returns the last k rows of the transcript of session for an agent of
// kind, under dirs. ok is false when no transcript is found.
func Read(ctx context.Context, dirs core.Dirs, kind core.Kind, session string, k int) (core.Tail, bool, error) {
	glob := pattern(dirs, kind, session)
	if session == "" || glob == "" {
		return core.Tail{}, false, nil
	}
	switch kind {
	case core.Claude:
		return readJSONL(glob, k, claudeRow)
	case core.Codex:
		return readJSONL(glob, k, codexRow)
	case core.Pi:
		return readJSONL(glob, k, piRow)
	case core.Agy:
		return readAgy(ctx, glob, k)
	}
	return core.Tail{}, false, nil
}

// pattern is the glob of session's transcript for kind under dirs; "" when
// the kind keeps none there or its directory is unknown. Antigravity's is an
// exact file path.
func pattern(dirs core.Dirs, kind core.Kind, session string) string {
	var base string
	var elem []string
	switch kind {
	case core.Claude:
		base, elem = dirs.Claude, []string{"projects", "*", session + ".jsonl"}
	case core.Codex:
		base, elem = dirs.Codex, []string{"sessions", "*", "*", "*", "rollout-*-" + session + ".jsonl"}
	case core.Pi:
		base, elem = dirs.Pi, []string{"sessions", "*", "*_" + session + ".jsonl"}
	case core.Agy:
		base, elem = dirs.AgyCLI, []string{"conversations", session + ".db"}
	}
	if base == "" {
		return ""
	}
	return filepath.Join(append([]string{base}, elem...)...)
}

// ReadPath returns the last k rows of a specific transcript file path for an
// agent of kind. ok is false when path is empty or does not exist.
func ReadPath(ctx context.Context, path string, kind core.Kind, k int) (core.Tail, bool, error) {
	if path == "" {
		return core.Tail{}, false, nil
	}
	switch kind {
	case core.Claude:
		return readJSONLFile(path, k, claudeRow)
	case core.Codex:
		return readJSONLFile(path, k, codexRow)
	case core.Pi:
		return readJSONLFile(path, k, piRow)
	case core.Agy:
		return readAgy(ctx, path, k)
	}
	return core.Tail{}, false, nil
}

// readJSONL reads the last k rows that parse maps of the newest file
// matching pattern.
func readJSONL(pattern string, k int, parse func(map[string]any) []core.Row) (core.Tail, bool, error) {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return core.Tail{}, false, err
	}
	return readJSONLFile(newest(matches), k, parse)
}

// openRegular opens path without blocking and only when what opened is a
// regular file: a FIFO at a reported path would wait for a writer past any
// deadline.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: not a regular file (%s)", path, info.Mode().Type())
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func readJSONLFile(path string, k int, parse func(map[string]any) []core.Row) (core.Tail, bool, error) {
	f, info, err := openRegular(path)
	if errors.Is(err, os.ErrNotExist) {
		return core.Tail{}, false, nil
	}
	if err != nil {
		return core.Tail{}, false, err
	}
	defer f.Close()
	if info.Size() > tailBytes {
		if _, err := f.Seek(info.Size()-tailBytes, io.SeekStart); err != nil {
			return core.Tail{}, false, err
		}
	}
	t := core.Tail{Source: path, LastAt: info.ModTime()}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	first := info.Size() > tailBytes // a partial first line is skipped
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue
		}
		t.Rows = append(t.Rows, parse(m)...)
	}
	t.Pending = pending(t.Rows)
	if len(t.Rows) > k {
		t.Rows = t.Rows[len(t.Rows)-k:]
	}
	if n := len(t.Rows); n > 0 && t.Rows[n-1].At.After(t.LastAt) {
		t.LastAt = t.Rows[n-1].At
	}
	return t, true, nil
}

// pending are the tool calls among rows whose result never came, oldest
// first.
func pending(rows []core.Row) []core.Row {
	results := map[string]bool{}
	for _, r := range rows {
		if r.Kind == "tool_result" && r.ToolID != "" {
			results[r.ToolID] = true
		}
	}
	var out []core.Row
	for _, r := range rows {
		if r.Kind == "tool_call" && r.ToolID != "" && !results[r.ToolID] {
			out = append(out, r)
		}
	}
	return out
}

func newest(paths []string) string {
	best, bestAt := paths[0], time.Time{}
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.ModTime().After(bestAt) {
			best, bestAt = p, info.ModTime()
		}
	}
	return best
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func when(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// textOnly joins the text blocks of a content array or string, leaving tool
// blocks to their own rows.
func textOnly(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok && (str(m, "type") == "text" || str(m, "type") == "input_text" || str(m, "type") == "output_text") {
				parts = append(parts, str(m, "text"))
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// contentText joins the text of a content array or string, and the error
// fields a harness writes beside it.
func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch str(m, "type") {
			case "text", "input_text", "output_text":
				parts = append(parts, str(m, "text"))
			case "tool_result":
				parts = append(parts, contentText(m["content"]))
			case "tool_use", "toolCall":
				parts = append(parts, str(m, "name")+"(…)")
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// claudeRow: assistant rows carry text and tool_use blocks (isApiErrorMessage
// marks an API error); user rows carry tool_result blocks (is_error) or the
// user's text. Each tool block is its own row, so parallel calls keep their
// pairing.
func claudeRow(m map[string]any) []core.Row {
	typ := str(m, "type")
	if typ != "assistant" && typ != "user" {
		return nil
	}
	msg, _ := m["message"].(map[string]any)
	id, at := str(m, "uuid"), when(str(m, "timestamp"))
	var out []core.Row
	text := textOnly(msg["content"])
	if e, _ := m["isApiErrorMessage"].(bool); e {
		return []core.Row{{ID: id, At: at, Kind: "error", Text: text, Error: true}}
	}
	n := 0
	if items, ok := msg["content"].([]any); ok {
		for _, item := range items {
			b, _ := item.(map[string]any)
			switch str(b, "type") {
			case "tool_use":
				n++
				out = append(out, core.Row{ID: id + "/" + str(b, "id"), At: at, Kind: "tool_call", Text: str(b, "name") + "(…)", ToolID: str(b, "id")})
			case "tool_result":
				n++
				r := core.Row{ID: id + "/" + str(b, "tool_use_id"), At: at, Kind: "tool_result", Text: contentText(b["content"]), ToolID: str(b, "tool_use_id")}
				if e, _ := b["is_error"].(bool); e {
					r.Error = true
				}
				out = append(out, r)
			}
		}
	}
	if n == 0 || strings.TrimSpace(text) != "" && typ == "assistant" {
		out = append([]core.Row{{ID: id, At: at, Kind: "message", Text: text}}, out...)
	}
	return out
}

// codexRow: response_item rows carry messages, tool calls and their outputs;
// an event_msg of type error or carrying a non-null error object (such as an
// aborted task_complete) is the harness's own error flag.
func codexRow(m map[string]any) []core.Row {
	p, _ := m["payload"].(map[string]any)
	if p == nil {
		return nil
	}
	r := core.Row{ID: str(m, "ordinal"), At: when(str(m, "timestamp"))}
	if r.ID == "" {
		if n, ok := m["ordinal"].(float64); ok {
			r.ID = strconv.Itoa(int(n))
		}
	}
	switch str(m, "type") {
	case "event_msg":
		switch {
		case str(p, "type") == "error":
			r.Kind, r.Error, r.Text, r.ToolID = "error", true, str(p, "message"), str(p, "turn_id")
		default:
			errObj, _ := p["error"].(map[string]any)
			msg := str(errObj, "message")
			if msg == "" {
				return nil
			}
			r.Kind, r.Error, r.Text, r.ToolID = "error", true, msg, str(p, "turn_id")
		}
	case "response_item":
		switch str(p, "type") {
		case "message", "agent_message":
			if role := str(p, "role"); role != "" && role != "user" && role != "assistant" {
				return nil // developer and system rows are the prompt, not the conversation
			}
			r.Kind, r.Text = "message", contentText(p["content"])
			if r.Text == "" {
				r.Text = str(p, "text")
			}
		case "function_call", "custom_tool_call":
			r.Kind, r.ToolID, r.Text = "tool_call", str(p, "call_id"), str(p, "name")+"(…)"
		case "function_call_output", "custom_tool_call_output":
			r.Kind, r.ToolID, r.Text = "tool_result", str(p, "call_id"), contentText(p["output"])
		default:
			return nil
		}
	default:
		return nil
	}
	return []core.Row{r}
}

// piRow: message rows carry the role; an assistant message's stopReason
// "error" and errorMessage, and a toolResult's isError, are the flags. Each
// toolCall block is its own row.
func piRow(m map[string]any) []core.Row {
	if str(m, "type") != "message" {
		return nil
	}
	msg, _ := m["message"].(map[string]any)
	id, at := str(m, "id"), when(str(m, "timestamp"))
	switch str(msg, "role") {
	case "assistant":
		r := core.Row{ID: id, At: at, Kind: "message", Text: contentText(msg["content"])}
		if str(msg, "stopReason") == "error" {
			r.Kind, r.Error = "error", true
		}
		if e := str(msg, "errorMessage"); e != "" {
			r.Error, r.Text = true, strings.TrimSpace(r.Text+" "+e)
		}
		out := []core.Row{r}
		if items, ok := msg["content"].([]any); ok {
			for _, item := range items {
				if b, _ := item.(map[string]any); str(b, "type") == "toolCall" {
					out = append(out, core.Row{ID: id + "/" + str(b, "id"), At: at, Kind: "tool_call", Text: str(b, "name") + "(…)", ToolID: str(b, "id")})
				}
			}
		}
		return out
	case "toolResult":
		r := core.Row{ID: id, At: at, Kind: "tool_result", Text: contentText(msg["content"]), ToolID: str(msg, "toolCallId")}
		if e, _ := msg["isError"].(bool); e {
			r.Error = true
		}
		return []core.Row{r}
	}
	return []core.Row{{ID: id, At: at, Kind: "message", Text: contentText(msg["content"])}}
}

// readAgy reads the last k steps of a conversation database: a step with
// error_details is a tool or step failure (Kind "tool_result", Error true);
// turn-level errors in Antigravity are reported by its Stop hook. Steps carry
// no timestamp, so the database's modification time stands for the last row.
func readAgy(ctx context.Context, path string, k int) (core.Tail, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return core.Tail{}, false, nil
	}
	if err != nil {
		return core.Tail{}, false, err
	}
	q := "select idx, status, coalesce(quote(error_details),'') from steps order by idx desc limit " + strconv.Itoa(k)
	out, err := exec.CommandContext(ctx, "sqlite3", "-readonly", "-separator", "\t", path, q).Output()
	if err != nil {
		return core.Tail{}, false, err
	}
	// New commits land in the -wal file first, and the main file may stay
	// untouched for an hour: activity is the newer of the two. The rows
	// carry no time of their own, so theirs stays unknown.
	last := info.ModTime()
	if wal, err := os.Stat(path + "-wal"); err == nil && wal.ModTime().After(last) {
		last = wal.ModTime()
	}
	t := core.Tail{Source: path, LastAt: last}
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		cells := strings.SplitN(string(lines[i]), "\t", 3)
		if len(cells) < 2 {
			continue
		}
		r := core.Row{ID: cells[0], Kind: "message", Text: "step status " + cells[1]}
		if len(cells) == 3 && cells[2] != "" && cells[2] != "NULL" && cells[2] != "''" {
			r.Kind, r.Error = "tool_result", true
			r.Text += " " + printable(cells[2])
		}
		t.Rows = append(t.Rows, r)
	}
	return t, true, nil
}

// printable keeps the readable runs of a quoted blob (a protobuf with the
// message text inside), dropping the framing bytes.
func printable(quoted string) string {
	if strings.HasPrefix(quoted, "X'") {
		b, err := hexDecode(strings.TrimSuffix(strings.TrimPrefix(quoted, "X'"), "'"))
		if err == nil {
			quoted = string(b)
		}
	}
	var out []string
	var run []rune
	flush := func() {
		if len(run) >= 4 {
			out = append(out, string(run))
		}
		run = run[:0]
	}
	for _, c := range quoted {
		if c >= 0x20 && c != 0x7f || c == '\n' {
			run = append(run, c)
		} else {
			flush()
		}
	}
	flush()
	return strings.Join(out, " ")
}

func hexDecode(s string) ([]byte, error) {
	out := make([]byte, 0, len(s)/2)
	for i := 0; i+1 < len(s); i += 2 {
		v, err := strconv.ParseUint(s[i:i+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out = append(out, byte(v))
	}
	return out, nil
}

// Cwd is the working directory the transcript of session names: Claude rows
// carry cwd, Codex's session_meta does; pi and Antigravity name none here.
func Cwd(ctx context.Context, dirs core.Dirs, kind core.Kind, session string) string {
	var key string
	switch kind {
	case core.Claude:
		key = "cwd"
	case core.Codex:
		key = "session_meta"
	default:
		return ""
	}
	glob := pattern(dirs, kind, session)
	if glob == "" {
		return ""
	}
	matches, err := filepath.Glob(glob)
	if err != nil || len(matches) == 0 {
		return ""
	}
	f, err := os.Open(newest(matches))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for n := 0; sc.Scan() && n < 200; n++ {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if key == "cwd" {
			if c := str(m, "cwd"); c != "" {
				return c
			}
			continue
		}
		if str(m, "type") == "session_meta" {
			if p, _ := m["payload"].(map[string]any); p != nil {
				return str(p, "cwd")
			}
		}
	}
	return ""
}
