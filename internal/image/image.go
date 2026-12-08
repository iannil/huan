// Package image re-exports pkg/image.ImageProcessor and runs registered processors.
package image

import (
	"fmt"

	"github.com/iannil/huan/internal/plugin"
	pkgimage "github.com/iannil/huan/pkg/image"
)

// ImageProcessor is an alias of pkg/image.ImageProcessor.
type ImageProcessor = pkgimage.ImageProcessor

// RunProcessors executes all registered ImageProcessor plugins.
func RunProcessors(outputDir, sourceDir string, registry *plugin.Registry) error {
	for _, p := range plugin.Find[ImageProcessor](registry) {
		if err := p.Process(outputDir, sourceDir); err != nil {
			return fmt.Errorf("image pipeline: process: %w", err)
		}
	}
	return nil
}
