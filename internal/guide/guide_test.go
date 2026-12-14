package guide_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/blob"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/guide"
)

// OWL-16: the mail topic must keep the 16 KiB lossless read-side preview
// threshold distinct from the 256 KiB send limit, forbid compressing bodies
// to dodge the 16 KiB default, and document per-message same-thread fallback
// when combined verbatim relays exceed 256 KiB.
func TestMailTopicPayloadLimitsAndLosslessPreview(t *testing.T) {
	tp, ok := guide.Find("mail")
	if !ok {
		t.Fatal("missing mail topic")
	}
	if tp.Size > guide.MaxTopic {
		t.Errorf("mail topic is %d bytes, over MaxTopic (%d)", tp.Size, guide.MaxTopic)
	}

	flat := strings.Join(strings.Fields(tp.Markdown), " ")
	for _, want := range []string{
		fmt.Sprintf("`--max-body-bytes` (default %d, %d KiB; max %d) is only the lossless read-side inline preview threshold, not a send limit", blob.DefaultMax, blob.DefaultMax>>10, cli.BodyMax),
		"spills intact to the 0600 file in `full_path`",
		fmt.Sprintf("the send limit is %d KiB (%d bytes, `BodyMax`)", cli.BodyMax>>10, cli.BodyMax),
		"prefer `--body @FILE` for large bodies",
		"Send full bodies rather than compressing them to avoid the 16 KiB read-side preview default; recipients read `full_path` or pass `--max-body-bytes 262144`",
		fmt.Sprintf("corex mail read --id <id> --max-body-bytes %d --json", cli.BodyMax),
		"If combining several relayed bodies exceeds 256 KiB, send each verbatim on the same `--thread` with a subject part count (1/N)",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("mail topic lacks %q", want)
		}
	}
}
