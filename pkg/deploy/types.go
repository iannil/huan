// Package deploy defines the Deployer capability contract for huan plugins.
package deploy

import (
	"context"

	"github.com/iannil/huan/pkg/plugin"
)

// Deployer is the capability interface for plugins that publish build output.
type Deployer interface {
	plugin.Plugin
	Deploy(ctx context.Context, opts Options) (*Report, error)
}

// Options carries invocation-time deploy parameters.
type Options struct {
	SourceDir   string
	OutputDir   string
	Targets     []string
	DryRun      bool
	Concurrency int
	Pages       *PagesOptions
	R2          *R2Options
}

// PagesOptions carries Cloudflare Pages invocation-time parameters.
type PagesOptions struct {
	Branch        string
	CommitSHA     string
	CommitMessage string
}

// R2Options carries Cloudflare R2 invocation-time parameters.
type R2Options struct {
	Prune bool
}

// Report summarizes a deploy invocation.
type Report struct {
	TraceID    string        `json:"trace_id"`
	Target     string        `json:"target"`
	Attempted  int           `json:"attempted"`
	Succeeded  int           `json:"succeeded"`
	Failed     int           `json:"failed"`
	Skipped    int           `json:"skipped"`
	DurationMs int64         `json:"duration_ms"`
	Failures   []FileFailure `json:"failures,omitempty"`
}

// FileFailure describes a single file that failed during deploy.
type FileFailure struct {
	Path  string `json:"path"`
	Stage string `json:"stage"`
	Error string `json:"error"`
}
