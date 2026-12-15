// Package transcript reads the end of an agent's own conversation record,
// as its harness writes it, into core.Rows. Nothing here interprets text:
// only the harness's own fields (an error flag, a tool call id, a
// timestamp) are read, so the main agent can judge the rows itself.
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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
		return readJSONL(glob, k, decodeClaudeLine)
	case core.Codex:
		return readJSONL(glob, k, decodeCodexLine)
	case core.Pi:
		return readJSONL(glob, k, decodePiLine)
	case core.Agy:
		return readAgy(ctx, glob, k)
	}
	return core.Tail{}, false, nil
}

// baseDir returns the configured root directory for kind under dirs.
func baseDir(dirs core.Dirs, kind core.Kind) string {
	switch kind {
	case core.Claude:
		return dirs.Claude
	case core.Codex:
		return dirs.Codex
	case core.Pi:
		return dirs.Pi
	case core.Agy:
		return dirs.AgyCLI
	}
	return ""
}

// pattern is the glob of session's transcript for kind under dirs; "" when
// the kind keeps none there or its directory is unknown. Antigravity's is an
// exact file path.
func pattern(dirs core.Dirs, kind core.Kind, session string) string {
	base := baseDir(dirs, kind)
	if base == "" {
		return ""
	}
	var elem []string
	switch kind {
	case core.Claude:
		elem = []string{"projects", "*", session + ".jsonl"}
	case core.Codex:
		elem = []string{"sessions", "*", "*", "*", "rollout-*-" + session + ".jsonl"}
	case core.Pi:
		elem = []string{"sessions", "*", "*_" + session + ".jsonl"}
	case core.Agy:
		elem = []string{"conversations", session + ".db"}
	default:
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
		return readJSONLFile(path, k, decodeClaudeLine)
	case core.Codex:
		return readJSONLFile(path, k, decodeCodexLine)
	case core.Pi:
		return readJSONLFile(path, k, decodePiLine)
	case core.Agy:
		return readAgy(ctx, path, k)
	}
	return core.Tail{}, false, nil
}

type textMode uint8

const (
	textLiteral textMode = iota
	textModeTextOnly
	textModeContent
	textModeContentFallback
	textModeContentAppendErr
)

type deferredRow struct {
	row  core.Row
	raw  json.RawMessage
	mode textMode
}

type lineDecoder func([]byte, func(deferredRow))

func materialize(d deferredRow) core.Row {
	r := d.row
	switch d.mode {
	case textModeTextOnly:
		r.Text = textOnlyRaw(d.raw)
	case textModeContent:
		r.Text = contentTextRaw(d.raw)
	case textModeContentFallback:
		if s := contentTextRaw(d.raw); s != "" {
			r.Text = s
		}
	case textModeContentAppendErr:
		r.Text = strings.TrimSpace(contentTextRaw(d.raw) + " " + r.Text)
	}
	return r
}

// readJSONL reads the last k rows of the newest file matching pattern.
func readJSONL(pattern string, k int, decode lineDecoder) (core.Tail, bool, error) {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return core.Tail{}, false, err
	}
	return readJSONLFile(newest(matches), k, decode)
}

func readJSONLFile(path string, k int, decode lineDecoder) (core.Tail, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return core.Tail{}, false, nil
	}
	if err != nil {
		return core.Tail{}, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return core.Tail{}, false, err
	}
	if info.Size() > tailBytes {
		if _, err := f.Seek(info.Size()-tailBytes, io.SeekStart); err != nil {
			return core.Tail{}, false, err
		}
	}
	t := core.Tail{Source: path, LastAt: info.ModTime()}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	first := info.Size() > tailBytes // a partial first line is skipped

	var (
		ring        []deferredRow
		ringPos     int
		ringCount   int
		toolCalls   []core.Row
		toolResults map[string]struct{}
	)
	if k > 0 {
		ring = make([]deferredRow, k)
	}
	emit := func(d deferredRow) {
		if d.row.Kind == "tool_call" && d.row.ToolID != "" {
			toolCalls = append(toolCalls, d.row)
		} else if d.row.Kind == "tool_result" && d.row.ToolID != "" {
			if toolResults == nil {
				toolResults = make(map[string]struct{})
			}
			toolResults[d.row.ToolID] = struct{}{}
		}
		if k > 0 {
			ring[ringPos] = d
			ringPos++
			if ringPos == k {
				ringPos = 0
			}
			ringCount++
		}
	}

	for sc.Scan() {
		if first {
			first = false
			continue
		}
		decode(sc.Bytes(), emit)
	}

	for _, c := range toolCalls {
		if _, done := toolResults[c.ToolID]; !done {
			t.Pending = append(t.Pending, c)
		}
	}
	if k > 0 && ringCount > 0 {
		n := ringCount
		start := 0
		if n > k {
			n = k
			start = ringPos
		}
		t.Rows = make([]core.Row, n)
		for i := 0; i < n; i++ {
			t.Rows[i] = materialize(ring[(start+i)%k])
		}
	}
	if n := len(t.Rows); n > 0 && t.Rows[n-1].At.After(t.LastAt) {
		t.LastAt = t.Rows[n-1].At
	}
	return t, true, nil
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

// textOnlyRaw joins the text blocks of a JSON content array or string, leaving
// tool blocks to their own rows.
func textOnlyRaw(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	case '[':
		var items []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &items) != nil {
			return ""
		}
		var parts []string
		for _, item := range items {
			if item.Type == "text" || item.Type == "input_text" || item.Type == "output_text" {
				parts = append(parts, item.Text)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// contentTextRaw joins the text of a JSON content array or string, and the
// error fields a harness writes beside it.
func contentTextRaw(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	case '[':
		var items []struct {
			Type    string          `json:"type"`
			Text    string          `json:"text"`
			Name    string          `json:"name"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &items) != nil {
			return ""
		}
		var parts []string
		for _, item := range items {
			switch item.Type {
			case "text", "input_text", "output_text":
				parts = append(parts, item.Text)
			case "tool_result":
				parts = append(parts, contentTextRaw(item.Content))
			case "tool_use", "toolCall":
				parts = append(parts, item.Name+"(…)")
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

type claudeLine struct {
	Type              string `json:"type"`
	UUID              string `json:"uuid"`
	Timestamp         string `json:"timestamp"`
	IsApiErrorMessage bool   `json:"isApiErrorMessage"`
	Message           struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeContentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// decodeClaudeLine: assistant rows carry text and tool_use blocks
// (isApiErrorMessage marks an API error); user rows carry tool_result blocks
// (is_error) or the user's text. Each tool block is its own row, so parallel
// calls keep their pairing.
func decodeClaudeLine(data []byte, emit func(deferredRow)) {
	var line claudeLine
	if json.Unmarshal(data, &line) != nil {
		return
	}
	if line.Type != "assistant" && line.Type != "user" {
		return
	}
	id, at := line.UUID, when(line.Timestamp)
	content := bytes.TrimSpace(line.Message.Content)
	if line.IsApiErrorMessage {
		emit(deferredRow{
			row:  core.Row{ID: id, At: at, Kind: "error", Error: true},
			raw:  content,
			mode: textModeTextOnly,
		})
		return
	}
	var items []claudeContentBlock
	toolCount := 0
	sawText := false
	if len(content) > 0 && content[0] == '[' && json.Unmarshal(content, &items) == nil {
		for _, b := range items {
			switch b.Type {
			case "tool_use", "tool_result":
				toolCount++
			case "text", "input_text", "output_text":
				sawText = true
			}
		}
	}
	if toolCount == 0 {
		emit(deferredRow{
			row:  core.Row{ID: id, At: at, Kind: "message"},
			raw:  content,
			mode: textModeTextOnly,
		})
		return
	}
	if line.Type == "assistant" && sawText {
		if text := textOnlyRaw(content); strings.TrimSpace(text) != "" {
			emit(deferredRow{
				row:  core.Row{ID: id, At: at, Kind: "message", Text: text},
				mode: textLiteral,
			})
		}
	}
	for _, b := range items {
		switch b.Type {
		case "tool_use":
			emit(deferredRow{
				row:  core.Row{ID: id + "/" + b.ID, At: at, Kind: "tool_call", Text: b.Name + "(…)", ToolID: b.ID},
				mode: textLiteral,
			})
		case "tool_result":
			emit(deferredRow{
				row:  core.Row{ID: id + "/" + b.ToolUseID, At: at, Kind: "tool_result", Error: b.IsError, ToolID: b.ToolUseID},
				raw:  b.Content,
				mode: textModeContent,
			})
		}
	}
}

type codexOrdinal string

func (o *codexOrdinal) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*o = ""
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*o = codexOrdinal(s)
		return nil
	}
	var n float64
	if json.Unmarshal(data, &n) == nil {
		*o = codexOrdinal(strconv.Itoa(int(n)))
	} else {
		*o = ""
	}
	return nil
}

type codexLine struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Ordinal   codexOrdinal    `json:"ordinal"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type    string          `json:"type"`
	Message string          `json:"message"`
	TurnID  string          `json:"turn_id"`
	Error   json.RawMessage `json:"error"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Text    string          `json:"text"`
	CallID  string          `json:"call_id"`
	Name    string          `json:"name"`
	Output  json.RawMessage `json:"output"`
}

// decodeCodexLine: response_item rows carry messages, tool calls and their
// outputs; an event_msg of type error or carrying a non-null error object
// (such as an aborted task_complete) is the harness's own error flag.
func decodeCodexLine(data []byte, emit func(deferredRow)) {
	var line codexLine
	if json.Unmarshal(data, &line) != nil {
		return
	}
	if line.Type != "event_msg" && line.Type != "response_item" {
		return
	}
	payload := bytes.TrimSpace(line.Payload)
	if len(payload) == 0 || payload[0] != '{' {
		return
	}
	var p codexPayload
	if json.Unmarshal(payload, &p) != nil {
		return
	}
	r := core.Row{ID: string(line.Ordinal), At: when(line.Timestamp)}
	switch line.Type {
	case "event_msg":
		if p.Type == "error" {
			r.Kind, r.Error, r.Text, r.ToolID = "error", true, p.Message, p.TurnID
			emit(deferredRow{row: r, mode: textLiteral})
			return
		}
		errRaw := bytes.TrimSpace(p.Error)
		if len(errRaw) == 0 || errRaw[0] != '{' {
			return
		}
		var errObj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(errRaw, &errObj) != nil || errObj.Message == "" {
			return
		}
		r.Kind, r.Error, r.Text, r.ToolID = "error", true, errObj.Message, p.TurnID
		emit(deferredRow{row: r, mode: textLiteral})
	case "response_item":
		switch p.Type {
		case "message", "agent_message":
			if p.Role != "" && p.Role != "user" && p.Role != "assistant" {
				return // developer and system rows are the prompt, not the conversation
			}
			r.Kind, r.Text = "message", p.Text
			emit(deferredRow{row: r, raw: p.Content, mode: textModeContentFallback})
		case "function_call", "custom_tool_call":
			r.Kind, r.ToolID, r.Text = "tool_call", p.CallID, p.Name+"(…)"
			emit(deferredRow{row: r, mode: textLiteral})
		case "function_call_output", "custom_tool_call_output":
			r.Kind, r.ToolID = "tool_result", p.CallID
			emit(deferredRow{row: r, raw: p.Output, mode: textModeContent})
		}
	}
}

type piLine struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

type piMessage struct {
	Role         string          `json:"role"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	ToolCallID   string          `json:"toolCallId"`
	IsError      bool            `json:"isError"`
	Content      json.RawMessage `json:"content"`
}

type piToolBlock struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// decodePiLine: message rows carry the role; an assistant message's stopReason
// "error" and errorMessage, and a toolResult's isError, are the flags. Each
// toolCall block is its own row.
func decodePiLine(data []byte, emit func(deferredRow)) {
	var line piLine
	if json.Unmarshal(data, &line) != nil {
		return
	}
	if line.Type != "message" {
		return
	}
	var msg piMessage
	if msgRaw := bytes.TrimSpace(line.Message); len(msgRaw) > 0 && msgRaw[0] == '{' {
		_ = json.Unmarshal(msgRaw, &msg)
	}
	id, at := line.ID, when(line.Timestamp)
	switch msg.Role {
	case "assistant":
		r := core.Row{ID: id, At: at, Kind: "message"}
		if msg.StopReason == "error" {
			r.Kind, r.Error = "error", true
		}
		mode := textModeContent
		if msg.ErrorMessage != "" {
			r.Error, r.Text = true, msg.ErrorMessage
			mode = textModeContentAppendErr
		}
		emit(deferredRow{row: r, raw: msg.Content, mode: mode})
		content := bytes.TrimSpace(msg.Content)
		if len(content) > 0 && content[0] == '[' {
			var items []piToolBlock
			if json.Unmarshal(content, &items) == nil {
				for _, b := range items {
					if b.Type == "toolCall" {
						emit(deferredRow{
							row:  core.Row{ID: id + "/" + b.ID, At: at, Kind: "tool_call", Text: b.Name + "(…)", ToolID: b.ID},
							mode: textLiteral,
						})
					}
				}
			}
		}
	case "toolResult":
		emit(deferredRow{
			row:  core.Row{ID: id, At: at, Kind: "tool_result", Error: msg.IsError, ToolID: msg.ToolCallID},
			raw:  msg.Content,
			mode: textModeContent,
		})
	default:
		emit(deferredRow{
			row:  core.Row{ID: id, At: at, Kind: "message"},
			raw:  msg.Content,
			mode: textModeContent,
		})
	}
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
