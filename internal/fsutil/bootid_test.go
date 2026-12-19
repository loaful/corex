package fsutil

import "testing"

func TestBootIDNamesThisBoot(t *testing.T) {
	a, err := BootID()
	if err != nil || len(a) < 16 {
		t.Fatalf("BootID: %q %v", a, err)
	}
	if b, _ := BootID(); b != a {
		t.Fatalf("BootID changed within a boot: %q then %q", a, b)
	}
}
