package check

import (
	"strings"
	"testing"
)

func TestPrint(t *testing.T) {
	findings := []Finding{
		{OK, "connected", ""},
		{Info, "plans off", "turn on"},
		{Fail, "no extension", "line 1\nline 2"},
	}
	var b strings.Builder
	if err := Print(&b, "orders", findings); err != nil {
		t.Fatal(err)
	}
	want := `target orders
ok    connected
info  plans off
      Option: turn on
FAIL  no extension
      Fix: line 1
           line 2
`
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
	if !Failed(findings) || Failed(findings[:2]) {
		t.Error("Failed must be true only with a FAIL finding")
	}
}

func TestSupported(t *testing.T) {
	for version, want := range map[string]bool{
		"2.4.1": true, "2.2.0": true, "2.10.0": true, "3.0.0": true, "unknown": true,
		"2.1.1": false, "1.1.1": false,
	} {
		if got := supported(version); got != want {
			t.Errorf("supported(%q) = %v, want %v", version, got, want)
		}
	}
}
