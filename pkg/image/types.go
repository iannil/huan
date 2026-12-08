// Package image defines the ImageProcessor capability contract for plugins.
package image

import pkgplugin "github.com/iannil/huan/pkg/plugin"

// ImageProcessor compresses, converts, and resizes images in outputDir.
type ImageProcessor interface {
	pkgplugin.Plugin
	Process(outputDir, sourceDir string) error
}
