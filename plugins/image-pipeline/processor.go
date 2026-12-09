package main

import (
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/image/draw"
)

// ImageVariant represents a processed variant of an image.
type ImageVariant struct {
	RelPath string // relative path to the variant
	Width   int    // pixel width
	Format  string // file format extension
	Size    int64  // file size in bytes
}

// ProcessedImage holds the original image and all its variants.
type ProcessedImage struct {
	Original ImageAsset
	Variants []ImageVariant
}

// Process compresses, converts, and resizes images according to config.
// Returns the list of processed images with their variants.
func Process(assets []ImageAsset, cfg Config, outputDir string) ([]ProcessedImage, error) {
	var results []ProcessedImage
	var errs []error

	for _, asset := range assets {
		result := ProcessedImage{Original: asset}

		// Decode original image
		f, err := os.Open(asset.SrcPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("open %s: %w", asset.RelPath, err))
			continue
		}
		srcImg, _, err := image.Decode(f)
		f.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("decode %s: %w", asset.RelPath, err))
			continue
		}

		// Apply max dimension scaling
		img := srcImg
		if cfg.MaxDimension > 0 {
			img = scaleToFit(srcImg, cfg.MaxDimension)
		}

		// Determine working width for size labels
		bounds := img.Bounds()
		width := bounds.Dx()

		// Generate format variants for each size
		sizes := cfg.Sizes
		if len(sizes) == 0 {
			sizes = []int{width} // use original width as default
		}

		for _, size := range sizes {
			if cfg.SkipLarger && size > width {
				continue
			}

			// Scale image to this size
			var sizedImg image.Image
			if size == width {
				sizedImg = img
			} else {
				sizedImg = resizeWidth(img, size)
			}

			// Generate each format from config
			for _, format := range cfg.Formats {
				// Skip webp/avif since no real encoder is available
				if format != "jpg" {
					continue
				}

				variantName := variantFilename(asset.RelPath, size, format)
				variantPath := filepath.Join(outputDir, variantName)
				if err := os.MkdirAll(filepath.Dir(variantPath), 0755); err != nil {
					errs = append(errs, fmt.Errorf("mkdir %s: %w", filepath.Dir(variantPath), err))
					continue
				}

				outFile, err := os.Create(variantPath)
				if err != nil {
					errs = append(errs, fmt.Errorf("create %s: %w", variantName, err))
					continue
				}

				sizeBytes := encodeJPEG(outFile, sizedImg, cfg.Quality)
				outFile.Close()

				result.Variants = append(result.Variants, ImageVariant{
					RelPath: variantName,
					Width:   sizedImg.Bounds().Dx(),
					Format:  format,
					Size:    sizeBytes,
				})
			}

			// Always generate a JPEG variant for each size so the injector
			// always has jpg variants to work with (I7: PNG/GIF originals).
			variantName := variantFilename(asset.RelPath, size, "jpg")
			variantPath := filepath.Join(outputDir, variantName)
			if err := os.MkdirAll(filepath.Dir(variantPath), 0755); err != nil {
				errs = append(errs, fmt.Errorf("mkdir %s: %w", filepath.Dir(variantPath), err))
				continue
			}

			// Check if we already generated this variant from the config loop
			alreadyGenerated := false
			for _, v := range result.Variants {
				if v.RelPath == variantName {
					alreadyGenerated = true
					break
				}
			}
			if !alreadyGenerated {
				outFile, err := os.Create(variantPath)
				if err != nil {
					errs = append(errs, fmt.Errorf("create %s: %w", variantName, err))
					continue
				}

				sizeBytes := encodeJPEG(outFile, sizedImg, cfg.Quality)
				outFile.Close()

				result.Variants = append(result.Variants, ImageVariant{
					RelPath: variantName,
					Width:   sizedImg.Bounds().Dx(),
					Format:  "jpg",
					Size:    sizeBytes,
				})
			}
		}

		results = append(results, result)
	}

	if len(results) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("all images failed: %v", errs[0])
	}

	return results, nil
}

// scaleToFit scales the image so its longest side fits within maxDim.
func scaleToFit(img image.Image, maxDim int) image.Image {
	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 || maxDim <= 0 || (w <= maxDim && h <= maxDim) {
		return img
	}
	if w > h {
		return resizeWidth(img, maxDim)
	}
	// Portrait: scale by height, clamping width >= 1 to prevent 0-width images.
	newH := maxDim
	newW := max(w*maxDim/h, 1)
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	return dst
}

// resizeWidth scales the image to the target width, preserving aspect ratio.
func resizeWidth(img image.Image, targetWidth int) image.Image {
	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 || targetWidth <= 0 || w == targetWidth {
		return img
	}
	newH := max(h*targetWidth/w, 1)
	dst := image.NewRGBA(image.Rect(0, 0, targetWidth, newH))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	return dst
}

// variantFilename generates the filename for a processed variant.
// Examples: photo-480w.jpg, photo-768w.jpg, photo.jpg
func variantFilename(relPath string, width int, format string) string {
	ext := filepath.Ext(relPath)
	base := strings.TrimSuffix(relPath, ext)
	if width > 0 {
		return fmt.Sprintf("%s-%dw.%s", base, width, format)
	}
	return fmt.Sprintf("%s.%s", base, format)
}

// encodeJPEG encodes the image as JPEG and returns the file size.
func encodeJPEG(f *os.File, img image.Image, quality int) int64 {
	opts := &jpeg.Options{Quality: quality}
	if err := jpeg.Encode(f, img, opts); err != nil {
		return 0
	}
	info, _ := f.Stat()
	return info.Size()
}
