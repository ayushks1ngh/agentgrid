package app

import (
	"strings"
	"testing"
)

func TestPersonalDetailsAreRemovedFromExports(t *testing.T) {
	in := "Refund for asha@okbank, mail asha.k@example.com, call +91 9876543210 or 9876543210, PAN ABCDE1234F, Aadhaar 1234 5678 9012."
	got := RedactPII(in)
	for _, leak := range []string{"asha@okbank", "asha.k@example.com", "9876543210", "ABCDE1234F", "1234 5678 9012"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q survived: %s", leak, got)
		}
	}
	if !strings.Contains(got, "Refund for") {
		t.Errorf("ordinary words were removed too: %s", got)
	}
}
