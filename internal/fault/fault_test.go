package fault

import (
	"strings"
	"testing"
)

func TestBusyCodeAndTableContract(t *testing.T) {
	tbl := Table()
	if len(tbl) == 0 {
		t.Fatal("Table() returned empty")
	}
	if !Known(Busy) || ExitCode(Busy) != 5 {
		t.Fatalf("Busy: known=%v exit=%d, want true / 5", Known(Busy), ExitCode(Busy))
	}
	var busy Info
	for _, info := range tbl {
		if info.Code == Busy {
			busy = info
			break
		}
	}
	if !busy.Retryable {
		t.Errorf("Busy should default to retryable")
	}
	if strings.Contains(busy.Description, "only when the user says so") {
		t.Errorf("Busy description still claims --force always needs separate user wording: %q", busy.Description)
	}
	if !strings.Contains(busy.Description, "waking unread mail") || !strings.Contains(busy.Description, "command's guardrails") {
		t.Errorf("Busy description = %q, want waking unread mail + command guardrails", busy.Description)
	}
}
