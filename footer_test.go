package main

import (
	"strings"
	"testing"
)

func TestFooterShowsVersion(t *testing.T) {
	t.Parallel()

	var out strings.Builder
	if err := parseTemplates().ExecuteTemplate(&out, "footer", nil); err != nil {
		t.Fatalf("render footer: %v", err)
	}
	if want := "Version " + version; !strings.Contains(out.String(), want) {
		t.Fatalf("footer = %q, want it to contain %q", out.String(), want)
	}
}
