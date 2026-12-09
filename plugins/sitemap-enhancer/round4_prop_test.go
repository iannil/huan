package main

import "testing"

// TestProp_R4_SitemapEnhancer_GuessKindSlashlessHomeURL locks R4-C11:
// Absolute home URLs without a trailing slash (https://example.com) must be
// classified as "home", not "page".
func TestProp_R4_SitemapEnhancer_GuessKindSlashlessHomeURL(t *testing.T) {
	for _, u := range []string{"https://example.com", "http://example.com", "https://sub.example.com", "https://example.com/", "http://example.com/index.html", "/"} {
		if got := GuessKindFromURL(u); got != "home" {
			t.Fatalf("GuessKindFromURL(%q) = %q, want home", u, got)
		}
	}
}
