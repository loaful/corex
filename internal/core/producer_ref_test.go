package core

import (
	"strings"
	"testing"
)

// A producer's ref is inbox:, timer:, or feed: with its own grammar; the
// adapter's hub: and every other kind are refused, and a feed cursor may
// hold ':' but no control or format character.
func TestCheckProducerRef(t *testing.T) {
	instance := strings.Repeat("i", 128)
	// The spec's bound, written out: 256 bytes are taken, 257 are not.
	maximal := "feed:ticker:" + instance + ":" + strings.Repeat("9", 256-len("feed:ticker:"+instance+":"))
	for _, ok := range []string{
		"inbox:42", "timer:7", "timer:a:b", "inbox:" + strings.Repeat("x", 128),
		"feed:ticker:" + instance + ":17", "feed:ticker:inst-1:42", "feed:a:b:c:d", "feed:Tic.v2_x-1:é", maximal,
	} {
		if err := CheckProducerRef(ok); err != nil {
			t.Errorf("CheckProducerRef(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{
		"", "inbox", "inbox:", "timer:", "todo:1", "hub:1", "hub:", "Feed:ticker:1",
		"inbox:" + strings.Repeat("x", 129), "inbox:1\n", "inbox:-1", "inbox:a b",
		"feed:", "feed:ticker", "feed:ticker:", "feed::1", "feed:-x:1", "feed:ti/cker:1", "feed:ti cker:1",
		"feed:ticker:a\x01", "feed:ticker:a\nb", "feed:ticker:a\x1b[2J", "feed:ticker:\u202eevil", "feed:ticker:zero\u200bwidth",
		"feed:ticker:\xff", "feed:ticker:a\u2028b", "feed:ticker:a\u2029b", "feed:ticker:a\u0085b", "feed:ticker:soft\u00adhyphen", maximal + "9",
	} {
		if err := CheckProducerRef(bad); err == nil {
			t.Errorf("CheckProducerRef(%q) = nil, want a refusal", bad)
		}
	}
	if len(maximal) != 256 {
		t.Fatalf("the maximal ref is %d bytes, want 256", len(maximal))
	}
}
