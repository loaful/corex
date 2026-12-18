package main

import (
	"encoding/json"
	"testing"

	"github.com/loaful/corex/internal/fault"
)

// A dead-letter retry preview lists the dead letters the retry would move,
// as amq lists them, and refuses an id the queue lacks as the retry would.
func TestDLQRetryPlan(t *testing.T) {
	items := []map[string]any{
		{"id": "dlq_1", "original_id": "a", "failure_reason": "parse_error", "retry_count": 0, "retry_state": "ready", "box": "new", "path": "/x/dlq_1.md", "failure_detail": "d"},
		{"id": "dlq_2", "original_id": "b", "failure_reason": "unknown_recipient", "retry_count": float64(3), "retry_state": "pending", "box": "cur"},
	}
	// One retried amq's max times is held back, unless forced.
	all, err := dlqRetryPlan(items, "", "codex-01", false)
	would, _ := all["would_retry"].([]map[string]any)
	held, _ := all["held_back"].([]map[string]any)
	if err != nil || all["target"] != "all" || len(would) != 1 || would[0]["id"] != "dlq_1" || would[0]["path"] != nil || len(held) != 1 || held[0]["id"] != "dlq_2" || held[0]["reason"] == nil {
		t.Fatalf("--all: %v %v", all, err)
	}
	forced, err := dlqRetryPlan(items, "dlq_2", "codex-01", true)
	rows, _ := forced["would_retry"].([]map[string]any)
	if err != nil || len(rows) != 1 || rows[0]["id"] != "dlq_2" || rows[0]["retry_count"] != float64(3) || len(forced["held_back"].([]map[string]any)) != 0 {
		t.Fatalf("--id dlq_2 --force: %v %v", forced, err)
	}
	if one, err := dlqRetryPlan(items, "dlq_2", "codex-01", false); err != nil || len(one["would_retry"].([]map[string]any)) != 0 {
		t.Fatalf("--id dlq_2: %v %v", one, err)
	}
	if _, err := dlqRetryPlan(items, "dlq_9", "codex-01", false); err == nil || !isNotFound(err) {
		t.Errorf("an unknown id: %v", err)
	}
	if empty, err := dlqRetryPlan(nil, "", "codex-01", false); err != nil || len(empty["would_retry"].([]map[string]any)) != 0 {
		t.Errorf("an empty queue: %v %v", empty, err)
	}
}

// epic close --dry-run needs no --asked: it reaches the lookup a close
// makes (here no Epic: not_found), while a close without it is still the
// named confirmation.
func TestEpicCloseDryRunNeedsNoWords(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"epic", "close", s}, 2, "confirmation_required"},
		{[]string{"epic", "close", s, "--dry-run"}, 4, "not_found"},
		{[]string{"epic", "close", s, "--asked", "close it", "--dry-run"}, 4, "not_found"},
	})
}

func isNotFound(err error) bool {
	f, ok := fault.As(err)
	return ok && f.Code == fault.NotFound
}

// agent collect --dry-run outside Rex previews each of its steps: what the
// collect, the roster sweep, and amq's history cleanup would change.
func TestAgentCollectPreviewsEveryStep(t *testing.T) {
	isolate(t)
	stubTools(t)
	t.Setenv("REX_BLOCK", "")
	code, env := machine(t, "agent", "collect", "--dry-run")
	var data struct {
		Collect map[string]any `json:"collect"`
		Roster  map[string]any `json:"roster"`
		History *struct {
			Count int `json:"count"`
		} `json:"history"`
	}
	if code != 0 || json.Unmarshal(env.Data, &data) != nil || data.Collect["would_park"] == nil || data.Roster["would_consider"] == nil || data.History == nil {
		t.Fatalf("exit %d %s %+v", code, env.Data, env.Error)
	}
}
