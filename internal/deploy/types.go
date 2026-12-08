// Package deploy re-exports pkg/deploy types for internal call sites.
package deploy

import pkgdeploy "github.com/iannil/huan/pkg/deploy"

type (
	Deployer     = pkgdeploy.Deployer
	Options      = pkgdeploy.Options
	PagesOptions = pkgdeploy.PagesOptions
	R2Options    = pkgdeploy.R2Options
	Report       = pkgdeploy.Report
	FileFailure  = pkgdeploy.FileFailure
)
