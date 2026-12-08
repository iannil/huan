package main

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// Property for fix commits: 4ac2eee (add picture parent check, optimize lookup and regex),
// bb3e2e9 (webp/png support), 785b3e2.
func TestProp_ImagePipelinePictureParentNeverDoubleWrapped(t *testing.T) {
	r := rand.New(rand.NewPCG(0x1a9e01, 0x7777))
	cfg := Config{InjectSrcset: true, InjectPicture: true, InjectLazyLoading: true}
	cfg.defaults(map[string]any{})

	for trial := 0; trial < 60; trial++ {
		name := fmt.Sprintf("pic-%d.png", trial)
		proc := []ProcessedImage{{
			Original: ImageAsset{RelPath: "img/" + name, Width: 1200, Height: 800},
			Variants: []ImageVariant{
				{RelPath: fmt.Sprintf("img/pic-%d-640.webp", trial), Width: 640, Format: "webp"},
			},
		}}
		// Existing <picture> around <img> must NEVER produce nested <picture><picture> (4ac2eee).
		alreadyWrapped := fmt.Sprintf(`<picture><source srcset="/img/pic-%d-640.webp" type="image/webp"><img src="/img/%s" alt="a%d"></picture>`, trial, name, r.IntN(100))
		out := injectHTML(alreadyWrapped, proc, cfg)
		if strings.Count(out, "<picture>") != 1 {
			t.Fatalf("trial %d: <picture> parent double-wrapped: %q", trial, out)
		}
	}
}
