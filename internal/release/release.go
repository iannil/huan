// Package release implements cross-compiled local release packaging for huan.
package release

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/iannil/huan/internal/observability"
)

type (
	Target  struct{ OS, Arch string }
	Options struct {
		Version, OutDir, SourceDir, TraceID string
		Targets                             []Target
		DryRun                              bool
	}
	Artifact struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
		Binary string `json:"binary"`
		OS     string `json:"os"`
		Arch   string `json:"arch"`
	}
	Failure struct {
		Target Target `json:"target"`
		Phase  string `json:"phase"`
		Error  string `json:"error"`
	}
	Report struct {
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
	ArchiveMember struct {
		Name, Path string
		Mode       os.FileMode
	}
	Builder interface {
		Build(ctx context.Context, target Target, outPath string) error
	}
	GoBuildBuilder struct {
		SourceDir string
		Logger    *observability.Logger
	}
	MockBuilder struct {
		FailTargets map[Target]error
		BuildLog    []Target
		Content     []byte
	}
)

const spanMain = "release"

var (
	StandardTargets = []Target{{"darwin", "amd64"}, {"darwin", "arm64"}, {"linux", "amd64"}, {"linux", "arm64"}, {"windows", "amd64"}}
	zeroTime        = time.Unix(0, 0).UTC()
	semverPattern   = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*)?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)
)

func (t Target) String() string                 { return t.OS + "/" + t.Arch }
func ChecksumsFilename(version string) string   { return fmt.Sprintf("huan_%s_checksums.txt", version) }
func ManifestFilename(version string) string    { return fmt.Sprintf("huan_%s_manifest.json", version) }
func OutDir(outRoot, version string) string     { return filepath.Join(outRoot, version) }
func HostTarget() Target                        { return Target{OS: runtime.GOOS, Arch: runtime.GOARCH} }
func ChecksumsLine(filename, sha string) string { return fmt.Sprintf("%s  %s\n", sha, filename) }
func BinaryName(t Target) string {
	return map[bool]string{false: "huan", true: "huan.exe"}[t.OS == "windows"]
}
func ArchiveName(t Target, version string) string {
	return fmt.Sprintf("huan_%s_%s_%s.%s", version, t.OS, t.Arch, map[bool]string{false: "tar.gz", true: "zip"}[t.OS == "windows"])
}
func CreateArchive(outFile string, target Target, members []ArchiveMember) error {
	return map[bool]func(string, []ArchiveMember) error{false: CreateTarGZ, true: CreateZip}[target.OS == "windows"](outFile, members)
}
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
func (b *GoBuildBuilder) Build(ctx context.Context, target Target, outPath string) (err error) {
	spanID := "build-" + target.OS + "-" + target.Arch
	b.Logger.LogFunctionStart(spanID, map[string]any{"target": target.String(), "out_path": outPath})
	defer func() {
		if err != nil {
			b.Logger.LogError(spanID, err, nil)
		} else {
			b.Logger.LogFunctionEnd(spanID, 0, map[string]any{"target": target.String()})
		}
	}()
	if err = os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(outPath), err)
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", outPath, "./cmd/huan")
	var stderr strings.Builder
	cmd.Dir, cmd.Env, cmd.Stderr = b.SourceDir, append(os.Environ(), "CGO_ENABLED=0", "GOOS="+target.OS, "GOARCH="+target.Arch), &stderr
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("go build %s: %w; stderr: %s", target, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
func (m *MockBuilder) Build(_ context.Context, target Target, outPath string) error {
	m.BuildLog = append(m.BuildLog, target)
	if err, ok := m.FailTargets[target]; ok {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(outPath), err)
	}
	if m.Content != nil {
		return os.WriteFile(outPath, m.Content, 0o755)
	}
	return os.WriteFile(outPath, []byte("mock binary for "+target.String()), 0o755)
}
func Release(ctx context.Context, opts Options, builder Builder, logger *observability.Logger) (*Report, error) {
	start := time.Now()
	fail := func(span string, err error) (*Report, error) { logger.LogError(span, err, nil); return nil, err }
	logger.LogFunctionStart("validate", map[string]any{"version": opts.Version, "targets": len(opts.Targets), "dry_run": opts.DryRun})
	if err := ValidateVersion(opts.Version); err != nil {
		return fail("validate", fmt.Errorf("version: %w", err))
	}
	if len(opts.Targets) == 0 {
		return fail("validate", fmt.Errorf("no targets specified"))
	}
	if lp := filepath.Join(opts.SourceDir, "LICENSE"); func() bool { _, err := os.Stat(lp); return err != nil }() {
		return fail("validate", fmt.Errorf("LICENSE not found at %s — public binary release requires a license (add one before running huan release)", lp))
	}
	logger.LogFunctionEnd("validate", time.Since(start), nil)
	tmpRoot, err := os.MkdirTemp("", "huan-release-*")
	if err != nil {
		return fail(spanMain, fmt.Errorf("mkdir temp: %w", err))
	}
	defer os.RemoveAll(tmpRoot)
	logger.Log(spanMain, observability.EventPoint, map[string]any{"tmp_root": tmpRoot})
	finalDir := map[bool]string{false: opts.OutDir, true: filepath.Join(tmpRoot, "stage")}[opts.DryRun]
	if err := os.MkdirAll(finalDir, 0o755); err != nil {
		return fail(spanMain, fmt.Errorf("mkdir out %s: %w", finalDir, err))
	}
	targetStrs := make([]string, len(opts.Targets))
	for i, t := range opts.Targets {
		targetStrs[i] = t.String()
	}
	report := &Report{TraceID: logger.TraceID(), Version: opts.Version, GoVersion: runtime.Version(), OutDir: finalDir, Targets: targetStrs, DryRun: opts.DryRun, BuildTime: start.UTC().Format(time.RFC3339Nano)}
	if sha, dirty, ok := gitInfo(opts.SourceDir); ok {
		report.GitSHA, report.GitDirty = sha, dirty
	}
	for _, target := range opts.Targets {
		if art, fl := buildTarget(ctx, opts, target, builder, logger, tmpRoot, finalDir); fl != nil {
			report.Failures = append(report.Failures, *fl)
		} else {
			report.Artifacts = append(report.Artifacts, *art)
		}
	}
	record := func(phase, key string, fn func() (string, error)) {
		if p, err := fn(); err != nil {
			logger.LogError(spanMain, err, nil)
			report.Failures = append(report.Failures, Failure{Phase: phase, Error: err.Error()})
		} else {
			logger.Log(spanMain, observability.EventPoint, map[string]any{key: p})
		}
	}
	if len(report.Artifacts) > 0 {
		record("checksum", "checksums_path", func() (string, error) { return WriteChecksumsFile(finalDir, opts.Version, report.Artifacts) })
	}
	record("manifest", "manifest_path", func() (string, error) { return WriteManifest(finalDir, opts.Version, report) })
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
	archiveTmp, finalArchive := filepath.Join(tmpRoot, archiveName), filepath.Join(finalDir, archiveName)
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
	if err := os.Rename(archiveTmp, finalArchive); err != nil {
		if data, rErr := os.ReadFile(archiveTmp); rErr != nil {
			return fail("archive", fmt.Errorf("move archive %s → %s: %w (rename err: %v)", archiveTmp, finalArchive, rErr, err))
		} else if wErr := os.WriteFile(finalArchive, data, info.Mode()); wErr != nil {
			return fail("archive", fmt.Errorf("move archive %s → %s: %w (rename err: %v)", archiveTmp, finalArchive, wErr, err))
		}
	}
	logger.LogFunctionEnd(spanID, 0, map[string]any{"target": target.String(), "sha256": sha, "size": info.Size(), "path": finalArchive})
	return &Artifact{Name: archiveName, SHA256: sha, Size: info.Size(), Binary: BinaryName(target), OS: target.OS, Arch: target.Arch}, nil
}
func gitInfo(sourceDir string) (string, bool, bool) {
	run := func(args ...string) (string, error) {
		c := exec.Command("git", args...)
		c.Dir = sourceDir
		out, err := c.Output()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := run("rev-parse", "--short=7", "HEAD"); err == nil && out != "" {
		st, err := run("status", "--porcelain")
		return out, err == nil && st != "", true
	}
	return "", false, false
}
func writeArchive(outFile string, members []ArchiveMember, open func(*os.File) (io.Closer, func(ArchiveMember, os.FileInfo) (io.Writer, error))) error {
	f, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", outFile, err)
	}
	defer f.Close()
	closer, next := open(f)
	defer closer.Close()
	for _, m := range members {
		src, err := os.Open(m.Path)
		if err != nil {
			return fmt.Errorf("open %s: %w", m.Path, err)
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			return fmt.Errorf("stat %s: %w", m.Path, err)
		}
		w, err := next(m, info)
		if err == nil {
			_, err = io.Copy(w, src)
		}
		src.Close()
		if err != nil {
			return fmt.Errorf("archive %s: %w", m.Name, err)
		}
	}
	return nil
}
func CreateTarGZ(outFile string, members []ArchiveMember) error {
	return writeArchive(outFile, members, func(f *os.File) (io.Closer, func(ArchiveMember, os.FileInfo) (io.Writer, error)) {
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		return multiCloser{tw, gz}, func(m ArchiveMember, info os.FileInfo) (io.Writer, error) {
			return tw, tw.WriteHeader(&tar.Header{Name: m.Name, Mode: int64(m.Mode.Perm()), Size: info.Size(), ModTime: zeroTime, Typeflag: tar.TypeReg, Format: tar.FormatGNU})
		}
	})
}
func CreateZip(outFile string, members []ArchiveMember) error {
	return writeArchive(outFile, members, func(f *os.File) (io.Closer, func(ArchiveMember, os.FileInfo) (io.Writer, error)) {
		zw := zip.NewWriter(f)
		return zw, func(m ArchiveMember, info os.FileInfo) (io.Writer, error) {
			h, err := zip.FileInfoHeader(info)
			if err != nil {
				return nil, err
			}
			h.Name, h.Method, h.Modified = m.Name, zip.Deflate, zeroTime
			return zw.CreateHeader(h)
		}
	})
}

type multiCloser []io.Closer

func (mc multiCloser) Close() (err error) {
	for _, c := range mc {
		if e := c.Close(); e != nil && err == nil {
			err = e
		}
	}
	return err
}
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func writeArtifactFile(outDir, filename, label string, data []byte) (string, error) {
	p := filepath.Join(outDir, filename)
	if err := atomicWrite(p, data, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", label, err)
	}
	return p, nil
}
func WriteChecksumsFile(outDir, version string, artifacts []Artifact) (string, error) {
	sorted := slices.Clone(artifacts)
	slices.SortFunc(sorted, func(a, b Artifact) int { return strings.Compare(a.Name, b.Name) })
	var sb strings.Builder
	for _, a := range sorted {
		sb.WriteString(ChecksumsLine(a.Name, a.SHA256))
	}
	return writeArtifactFile(outDir, ChecksumsFilename(version), "checksums", []byte(sb.String()))
}
func WriteManifest(outDir, version string, report *Report) (string, error) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal manifest: %w", err)
	}
	return writeArtifactFile(outDir, ManifestFilename(version), "manifest", append(data, '\n'))
}
func ParseManifest(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var r Report
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("unmarshal %s: %w", path, err)
	}
	return &r, nil
}
func atomicWrite(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpName := tmp.Name()
	if err = tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(data)
	}
	if closeErr := tmp.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}
