package main

import (
	"image"
	"testing"
)

// TestProp_R4_ImagePipeline_ExtremeAspectRatiosNeverPanicOrZeroDim locks R4-C6:
// scaleToFit and resizeWidth must never panic or produce 0-dimension images on
// extreme portrait/landscape aspect ratios (e.g. 1x2000, 2000x1).
func TestProp_R4_ImagePipeline_ExtremeAspectRatiosNeverPanicOrZeroDim(t *testing.T) {
	dims := [][2]int{{1, 2000}, {2000, 1}, {1, 5000}, {5000, 1}, {2, 3000}, {3000, 2}}
	for _, d := range dims {
		img := image.NewRGBA(image.Rect(0, 0, d[0], d[1]))
		scaled := scaleToFit(img, 1000)
		if scaled.Bounds().Dx() < 1 || scaled.Bounds().Dy() < 1 {
			t.Fatalf("scaleToFit(%dx%d, 1000) produced zero dim: %v", d[0], d[1], scaled.Bounds())
		}
		resized := resizeWidth(scaled, 480)
		if resized.Bounds().Dx() < 1 || resized.Bounds().Dy() < 1 {
			t.Fatalf("resizeWidth(%dx%d, 480) produced zero dim: %v", d[0], d[1], resized.Bounds())
		}
	}
}
