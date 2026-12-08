package main

import (
	"strings"
	"testing"
)

// Regression for SM-1: EnhanceSitemap preserves xmlns:xhtml and <xhtml:link rel="alternate" hreflang="..."/>.
func TestRegression_SM1_SitemapEnhancerPreservesHreflang(t *testing.T) {
	in := `<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:xhtml="http://www.w3.org/1999/xhtml">
  <url>
    <loc>https://example.com/posts/a/</loc>
    <xhtml:link rel="alternate" hreflang="en" href="https://example.com/en/posts/a/"/>
  </url>
</urlset>`
	cfg := DefaultConfig()
	out := EnhanceSitemap(in, &EnhanceOptions{
		DefaultPriority:   cfg.DefaultPriority,
		DefaultChangefreq: cfg.DefaultChangefreq,
	})
	if !strings.Contains(out, `xmlns:xhtml="http://www.w3.org/1999/xhtml"`) || !strings.Contains(out, `hreflang="en"`) {
		t.Fatalf("EnhanceSitemap stripped hreflang or xmlns:xhtml:\n%s", out)
	}
	if !strings.Contains(out, `<priority>`) || !strings.Contains(out, `<changefreq>`) {
		t.Fatalf("EnhanceSitemap did not add priority/changefreq:\n%s", out)
	}
}
