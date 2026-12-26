package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
)

// Used is the model and effort a conversation ran on, and when.
type Used struct {
	core.Launch
	At time.Time
}

// LastUsed is what the conversation session of an agent of kind ran on last,
// before the time before (zero: ever), as its harness recorded it. ok is
// false when there is no such record: no transcript, none that counts in it,
// or a kind whose transcript names no settings here (Pi, Antigravity). An
// error is a record that cannot be read, or that its CLI would not take; no
// older one stands in for it.
func LastUsed(ctx context.Context, dirs core.Dirs, kind core.Kind, session string, before time.Time) (used Used, ok bool, err error) {
	var mark string
	var settings func(line []byte) (model, effort string, at time.Time, ok bool)
	switch kind {
	case core.Claude:
		mark, settings = `"requestedModel"`, claudeSettings
	case core.Codex:
		mark, settings = `"thread_settings_applied"`, func(line []byte) (string, string, time.Time, bool) { return codexSettings(line, session) }
	default:
		return Used{}, false, nil
	}
	glob := pattern(dirs, kind, session)
	if session == "" || glob == "" {
		return Used{}, false, nil
	}
	matches, err := filepath.Glob(glob)
	if err != nil || len(matches) == 0 {
		return Used{}, false, err
	}
	path := newest(matches)
	var model, effort string
	err = linesFromEnd(ctx, path, func(line []byte) bool {
		// Only a line that names the field is decoded: these files reach
		// hundreds of megabytes.
		if !bytes.Contains(line, []byte(mark)) {
			return true
		}
		m, ef, at, counts := settings(line)
		if !counts || !before.IsZero() && !at.Before(before) {
			return true
		}
		model, effort, used.At, ok = m, ef, at, true
		return false
	})
	if errors.Is(err, os.ErrNotExist) {
		return Used{}, false, nil
	}
	if err != nil || !ok {
		return Used{}, false, err
	}
	if used.Launch, err = core.ParseLaunch(kind, model, effort); err != nil {
		return Used{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return used, true, nil
}

// claudeSettings reads an assistant entry of Claude Code's main conversation.
// A subagent's entry, one a skill made (its frontmatter may name a model for
// that turn alone), and one no model made say nothing of what the user set.
func claudeSettings(line []byte) (model, effort string, at time.Time, ok bool) {
	var x struct {
		Type           string    `json:"type"`
		Sidechain      bool      `json:"isSidechain"`
		Skill          string    `json:"attributionSkill"`
		RequestedModel string    `json:"requestedModel"`
		Effort         string    `json:"effort"`
		Timestamp      time.Time `json:"timestamp"`
		Message        struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &x) != nil || x.Type != "assistant" || x.Sidechain || x.Skill != "" ||
		x.RequestedModel == "" || x.RequestedModel == synthetic || x.Message.Model == synthetic {
		return "", "", time.Time{}, false
	}
	return x.RequestedModel, x.Effort, x.Timestamp, true
}

// synthetic is the model Claude Code names on an entry it wrote itself.
const synthetic = "<synthetic>"

// codexSettings reads the settings Codex records for thread as they are
// applied, a turn's or a change of the user's. It spells the effort core
// calls off "none".
func codexSettings(line []byte, thread string) (model, effort string, at time.Time, ok bool) {
	var x struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Settings struct {
				Model  string `json:"model"`
				Effort string `json:"reasoning_effort"`
			} `json:"thread_settings"`
		} `json:"payload"`
	}
	p := &x.Payload
	if json.Unmarshal(line, &x) != nil || x.Type != "event_msg" || p.Type != "thread_settings_applied" ||
		p.ThreadID != "" && p.ThreadID != thread || p.Settings.Model == "" {
		return "", "", time.Time{}, false
	}
	if effort = p.Settings.Effort; effort == "none" {
		effort = "off"
	}
	return p.Settings.Model, effort, x.Timestamp, true
}

// linesFromEnd gives each the lines of the regular file path, last first,
// until it returns false. A line ends at its newline or the end of the file.
func linesFromEnd(ctx context.Context, path string, each func(line []byte) bool) error {
	f, info, err := openRegular(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var rest []byte // the start of the file's part read so far, up to its first newline
	for end := info.Size(); end > 0; {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		// At least as much as is held over, so a line of any length is copied
		// a bounded number of times.
		n := min(end, max(tailBytes, int64(len(rest))))
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, end-n); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		end -= n
		rest = slices.Concat(buf, rest)
		for {
			i := bytes.LastIndexByte(rest, '\n')
			if i < 0 {
				break
			}
			if !each(rest[i+1:]) {
				return nil
			}
			rest = rest[:i]
		}
	}
	if len(rest) > 0 {
		each(rest)
	}
	return nil
}
