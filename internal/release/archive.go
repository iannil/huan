package release

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ArchiveMember is a single file to pack into an archive.
type ArchiveMember struct {
	Name, Path string
	Mode       os.FileMode
}

var zeroTime = time.Unix(0, 0).UTC()

func forEachMember(members []ArchiveMember, add func(ArchiveMember, os.FileInfo, *os.File) error) error {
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
		err = add(m, info, src)
		src.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// CreateTarGZ writes members as a deterministic flat gzipped tar archive.
func CreateTarGZ(outFile string, members []ArchiveMember) error {
	f, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", outFile, err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	return forEachMember(members, func(m ArchiveMember, info os.FileInfo, src *os.File) error {
		hdr := &tar.Header{
			Name: m.Name, Mode: int64(m.Mode.Perm()), Size: info.Size(),
			ModTime: zeroTime, Typeflag: tar.TypeReg, Format: tar.FormatGNU,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("tar header %s: %w", m.Name, err)
		}
		if _, err := io.Copy(tw, src); err != nil {
			return fmt.Errorf("tar copy %s: %w", m.Name, err)
		}
		return nil
	})
}

// CreateZip writes members as a deterministic flat zip archive.
func CreateZip(outFile string, members []ArchiveMember) error {
	f, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", outFile, err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	defer zw.Close()
	return forEachMember(members, func(m ArchiveMember, info os.FileInfo, src *os.File) error {
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return fmt.Errorf("zip header %s: %w", m.Name, err)
		}
		h.Name, h.Method, h.Modified = m.Name, zip.Deflate, zeroTime
		w, err := zw.CreateHeader(h)
		if err != nil {
			return fmt.Errorf("zip create %s: %w", m.Name, err)
		}
		if _, err := io.Copy(w, src); err != nil {
			return fmt.Errorf("zip copy %s: %w", m.Name, err)
		}
		return nil
	})
}

// CreateArchive dispatches to CreateTarGZ or CreateZip based on target OS.
func CreateArchive(outFile string, target Target, members []ArchiveMember) error {
	if target.OS == "windows" {
		return CreateZip(outFile, members)
	}
	return CreateTarGZ(outFile, members)
}

// SHA256File returns the hex-encoded SHA-256 digest of path.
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

// ChecksumsLine renders one shasum-compatible line.
func ChecksumsLine(filename, sha string) string { return fmt.Sprintf("%s  %s\n", sha, filename) }

// WriteChecksumsFile writes a sorted shasum-compatible checksums file atomically.
func WriteChecksumsFile(outDir, version string, artifacts []Artifact) (string, error) {
	sorted := slices.Clone(artifacts)
	slices.SortFunc(sorted, func(a, b Artifact) int { return strings.Compare(a.Name, b.Name) })
	var sb strings.Builder
	for _, a := range sorted {
		sb.WriteString(ChecksumsLine(a.Name, a.SHA256))
	}
	finalPath := filepath.Join(outDir, ChecksumsFilename(version))
	if err := atomicWrite(finalPath, []byte(sb.String()), 0o644); err != nil {
		return "", fmt.Errorf("write checksums: %w", err)
	}
	return finalPath, nil
}

// WriteManifest serializes report as indented JSON atomically.
func WriteManifest(outDir, version string, report *Report) (string, error) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal manifest: %w", err)
	}
	finalPath := filepath.Join(outDir, ManifestFilename(version))
	if err := atomicWrite(finalPath, append(data, '\n'), 0o644); err != nil {
		return "", fmt.Errorf("write manifest: %w", err)
	}
	return finalPath, nil
}

// ParseManifest reads and unmarshals a manifest JSON file.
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
