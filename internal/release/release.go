// Package release implements cross-compiled local release packaging for huan.
package release

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/iannil/huan/internal/observability"
)

// Target describes a GOOS/GOARCH pair to compile for.
type Target struct{ OS, Arch string }

// String returns "os/arch".
func (t Target) String() string { return t.OS + "/" + t.Arch }

// StandardTargets is the default platform matrix.
var StandardTargets = []Target{
	{"darwin", "amd64"}, {"darwin", "arm64"},
	{"linux", "amd64"}, {"linux", "arm64"},
	{"windows", "amd64"},
}

// Options configures a release invocation.
type Options struct {
	Version, OutDir, SourceDir, TraceID string
	Targets                             []Target
	DryRun                              bool
}

// Artifact describes one file in the release output.
type Artifact struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Binary string `json:"binary"`
	OS     string `json:"os"`
	Arch   string `json:"arch"`
}

// Failure captures a per-target error during the release pipeline.
type Failure struct {
	Target Target `json:"target"`
	Phase  string `json:"phase"`
	Error  string `json:"error"`
}

// Report is the machine-readable outcome of a release invocation.
type Report struct {
	TraceID    string     `json:"trace_id"`
	Version    string     `json:"version"`
	GoVersion  string     `json:"go_version"`
	GitSHA     string     `json:"git_sha,omitempty"`
	GitDirty   bool       `json:"git_dirty,omitempty"`
	BuildTime  string     `json:"build_time"`
	OutDir     string     `json:"out_dir"`
	Targets    []string   `json:"targets"`
	Artifacts  []Artifact `json:"artifacts"`
	DurationMs int64      `json:"duration_ms"`
	DryRun     bool       `json:"dry_run"`
	Failures   []Failure  `json:"failures,omitempty"`
}

// BinaryName returns "huan.exe" on windows and "huan" otherwise.
func BinaryName(t Target) string {
	if t.OS == "windows" {
		return "huan.exe"
	}
	return "huan"
}

// ArchiveName returns the release archive filename for t and version.
func ArchiveName(t Target, version string) string {
	ext := "tar.gz"
	if t.OS == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("huan_%s_%s_%s.%s", version, t.OS, t.Arch, ext)
}

// ChecksumsFilename returns the shasum-compatible checksums filename.
func ChecksumsFilename(version string) string { return fmt.Sprintf("huan_%s_checksums.txt", version) }

// ManifestFilename returns the JSON manifest filename.
func ManifestFilename(version string) string { return fmt.Sprintf("huan_%s_manifest.json", version) }

// OutDir returns the per-version release directory path under outRoot.
func OutDir(outRoot, version string) string { return filepath.Join(outRoot, version) }

// HostTarget returns the current host's Target.
func HostTarget() Target { return Target{OS: runtime.GOOS, Arch: runtime.GOARCH} }

var semverPattern = regexp.MustCompile(
	`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
		`(?:-(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*)?` +
		`(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`,
)

// ValidateVersion returns an error if v is not canonical semver without leading "v".
func ValidateVersion(v string) error {
	switch {
	case v == "":
		return fmt.Errorf("empty version")
	case strings.ContainsAny(v, " \t\n\r"):
		return fmt.Errorf("version %q contains whitespace", v)
	case strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V"):
		return fmt.Errorf("leading v not allowed: %q (use %q)", v, v[1:])
	case !semverPattern.MatchString(v):
		return fmt.Errorf("not semver: %q", v)
	}
	return nil
}

// Builder compiles huan for a single platform target.
type Builder interface {
	Build(ctx context.Context, target Target, outPath string) error
}

// GoBuildBuilder cross-compiles ./cmd/huan with CGO_ENABLED=0, -trimpath, and -ldflags="-s -w".
type GoBuildBuilder struct {
	SourceDir string
	Logger    *observability.Logger
}

// Build compiles huan for target into outPath.
func (b *GoBuildBuilder) Build(ctx context.Context, target Target, outPath string) error {
	spanID := "build-" + target.OS + "-" + target.Arch
	b.Logger.LogFunctionStart(spanID, map[string]any{"target": target.String(), "out_path": outPath})
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		err = fmt.Errorf("mkdir %s: %w", filepath.Dir(outPath), err)
		b.Logger.LogError(spanID, err, nil)
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", outPath, "./cmd/huan")
	cmd.Dir = b.SourceDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+target.OS, "GOARCH="+target.Arch)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		err = fmt.Errorf("go build %s: %w; stderr: %s", target, err, strings.TrimSpace(stderr.String()))
		b.Logger.LogError(spanID, err, nil)
		return err
	}
	b.Logger.LogFunctionEnd(spanID, 0, map[string]any{"target": target.String()})
	return nil
}

// MockBuilder is a test double for Builder.
type MockBuilder struct {
	FailTargets map[Target]error
	BuildLog    []Target
	Content     []byte
}

// Build writes a deterministic mock binary or returns a configured error.
func (m *MockBuilder) Build(_ context.Context, target Target, outPath string) error {
	m.BuildLog = append(m.BuildLog, target)
	if err, ok := m.FailTargets[target]; ok {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(outPath), err)
	}
	content := m.Content
	if content == nil {
		content = []byte("mock binary for " + target.String())
	}
	return os.WriteFile(outPath, content, 0o755)
}

const spanMain = "release"

// Release validates options, builds/archives/checksums each target, and emits checksums + manifest.
func Release(ctx context.Context, opts Options, builder Builder, logger *observability.Logger) (*Report, error) {
	start := time.Now()
	logger.LogFunctionStart("validate", map[string]any{"version": opts.Version, "targets": len(opts.Targets), "dry_run": opts.DryRun})
	if err := ValidateVersion(opts.Version); err != nil {
		err = fmt.Errorf("version: %w", err)
		logger.LogError("validate", err, nil)
		return nil, err
	}
	if len(opts.Targets) == 0 {
		err := fmt.Errorf("no targets specified")
		logger.LogError("validate", err, nil)
		return nil, err
	}
	licensePath := filepath.Join(opts.SourceDir, "LICENSE")
	if _, err := os.Stat(licensePath); err != nil {
		err = fmt.Errorf("LICENSE not found at %s — public binary release requires a license (add one before running huan release)", licensePath)
		logger.LogError("validate", err, nil)
		return nil, err
	}
	logger.LogFunctionEnd("validate", time.Since(start), nil)

	tmpRoot, err := os.MkdirTemp("", "huan-release-*")
	if err != nil {
		err = fmt.Errorf("mkdir temp: %w", err)
		logger.LogError(spanMain, err, nil)
		return nil, err
	}
	defer os.RemoveAll(tmpRoot)
	logger.Log(spanMain, observability.EventPoint, map[string]any{"tmp_root": tmpRoot})

	finalDir := opts.OutDir
	if opts.DryRun {
		finalDir = filepath.Join(tmpRoot, "stage")
	}
	if err := os.MkdirAll(finalDir, 0o755); err != nil {
		err = fmt.Errorf("mkdir out %s: %w", finalDir, err)
		logger.LogError(spanMain, err, nil)
		return nil, err
	}

	targetStrs := make([]string, len(opts.Targets))
	for i, t := range opts.Targets {
		targetStrs[i] = t.String()
	}
	report := &Report{
		TraceID: logger.TraceID(), Version: opts.Version, GoVersion: runtime.Version(),
		OutDir: finalDir, Targets: targetStrs, DryRun: opts.DryRun,
		BuildTime: start.UTC().Format(time.RFC3339Nano),
	}
	if sha, dirty, ok := gitInfo(opts.SourceDir); ok {
		report.GitSHA, report.GitDirty = sha, dirty
	}
	for _, target := range opts.Targets {
		if art, fail := buildTarget(ctx, opts, target, builder, logger, tmpRoot, finalDir); fail != nil {
			report.Failures = append(report.Failures, *fail)
		} else {
			report.Artifacts = append(report.Artifacts, *art)
		}
	}
	if len(report.Artifacts) > 0 {
		if p, err := WriteChecksumsFile(finalDir, opts.Version, report.Artifacts); err != nil {
			logger.LogError(spanMain, err, nil)
			report.Failures = append(report.Failures, Failure{Phase: "checksum", Error: err.Error()})
		} else {
			logger.Log(spanMain, observability.EventPoint, map[string]any{"checksums_path": p})
		}
	}
	if p, err := WriteManifest(finalDir, opts.Version, report); err != nil {
		logger.LogError(spanMain, err, nil)
		report.Failures = append(report.Failures, Failure{Phase: "manifest", Error: err.Error()})
	} else {
		logger.Log(spanMain, observability.EventPoint, map[string]any{"manifest_path": p})
	}
	report.DurationMs = time.Since(start).Milliseconds()
	logger.LogFunctionEnd(spanMain, time.Since(start), map[string]any{"artifacts": len(report.Artifacts), "failures": len(report.Failures)})
	return report, nil
}

func buildTarget(ctx context.Context, opts Options, target Target, builder Builder, logger *observability.Logger, tmpRoot, finalDir string) (*Artifact, *Failure) {
	spanID := "target-" + target.OS + "-" + target.Arch
	logger.LogFunctionStart(spanID, map[string]any{"target": target.String()})
	fail := func(phase string, err error) (*Artifact, *Failure) {
		logger.LogError(spanID, err, nil)
		return nil, &Failure{Target: target, Phase: phase, Error: err.Error()}
	}
	buildDir := filepath.Join(tmpRoot, target.OS+"-"+target.Arch)
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return fail("compile", fmt.Errorf("mkdir %s: %w", buildDir, err))
	}
	binaryPath := filepath.Join(buildDir, BinaryName(target))
	if err := builder.Build(ctx, target, binaryPath); err != nil {
		return nil, &Failure{Target: target, Phase: "compile", Error: err.Error()}
	}
	members := []ArchiveMember{{Name: BinaryName(target), Path: binaryPath, Mode: 0o755}}
	for _, name := range []string{"LICENSE", "README.md", "README.zh-CN.md"} {
		if p := filepath.Join(opts.SourceDir, name); func() bool { _, e := os.Stat(p); return e == nil }() {
			members = append(members, ArchiveMember{Name: name, Path: p, Mode: 0o644})
		}
	}
	archiveName := ArchiveName(target, opts.Version)
	archiveTmp := filepath.Join(tmpRoot, archiveName)
	if err := CreateArchive(archiveTmp, target, members); err != nil {
		return fail("archive", err)
	}
	sha, err := SHA256File(archiveTmp)
	if err != nil {
		return fail("checksum", err)
	}
	info, err := os.Stat(archiveTmp)
	if err != nil {
		return fail("checksum", err)
	}
	finalArchive := filepath.Join(finalDir, archiveName)
	if err := os.Rename(archiveTmp, finalArchive); err != nil {
		if copyErr := copyFile(archiveTmp, finalArchive); copyErr != nil {
			return fail("archive", fmt.Errorf("move archive %s → %s: %w (rename err: %v)", archiveTmp, finalArchive, copyErr, err))
		}
	}
	logger.LogFunctionEnd(spanID, 0, map[string]any{"target": target.String(), "sha256": sha, "size": info.Size(), "path": finalArchive})
	return &Artifact{Name: archiveName, SHA256: sha, Size: info.Size(), Binary: BinaryName(target), OS: target.OS, Arch: target.Arch}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func gitInfo(sourceDir string) (sha string, dirty bool, ok bool) {
	revCmd := exec.Command("git", "rev-parse", "--short=7", "HEAD")
	revCmd.Dir = sourceDir
	revOut, err := revCmd.Output()
	if err != nil {
		return "", false, false
	}
	if sha = strings.TrimSpace(string(revOut)); sha == "" {
		return "", false, false
	}
	statusCmd := exec.Command("git", "status", "--porcelain")
	statusCmd.Dir = sourceDir
	if out, err := statusCmd.Output(); err == nil {
		dirty = len(strings.TrimSpace(string(out))) > 0
	}
	return sha, dirty, true
}
