package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/plugin"
	"github.com/spf13/cobra"
)

const markdownDiskCacheBytes = 512 << 20

func addBuildCacheFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("noCache", false, "disable reusable build caches")
	cmd.Flags().String("cacheDir", "", "build cache root (default: $HUAN_HOME/cache)")
	cmd.Flags().Bool("full", false, "force a full build, ignoring the previous build snapshot")
	cmd.Flags().Bool("noSnapshot", false, "disable the build snapshot (incremental builds) without disabling other caches")
}

// executableHash is the SHA-256 hex digest of the running executable. It
// covers renderer code, dependencies and toolchain, so a rebuilt executable
// never reuses results (markdown cache, build snapshot) of an older one.
var executableHash = sync.OnceValues(func() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return fileSHA256(path)
})

func executableNamespace() (string, error) {
	hash, err := executableHash()
	if err != nil {
		return "", err
	}
	return "markdown-v1-" + hash, nil
}

// fileSHA256 returns the SHA-256 hex digest of the file at path.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func commandMarkdownCache(cmd *cobra.Command, timings *build.Timings) *build.MarkdownCache {
	disabled, _ := cmd.Flags().GetBool("noCache")
	if disabled {
		return nil
	}
	cache := build.NewMarkdownCache(devMarkdownCacheBytes)
	_ = timings.Measure("cli", "markdown cache preparation", func() error {
		dir := commandCacheDir(cmd)
		if dir == "" {
			return nil
		}

		namespace, err := executableNamespace()
		if err == nil {
			cache, err = build.NewPersistentMarkdownCache(devMarkdownCacheBytes, dir, namespace, markdownDiskCacheBytes)
		}
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: cache unavailable, using memory: %v\n", err)
			cache = build.NewMarkdownCache(devMarkdownCacheBytes)
		}
		return nil
	})
	return cache
}

func pruneCommandCache(cmd *cobra.Command, cache *build.MarkdownCache, timings *build.Timings) {
	_ = timings.Measure("cli", "markdown cache maintenance", func() error {
		if err := cache.PruneDisk(); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: cache maintenance: %v\n", err)
		}
		return nil
	})
}

// commandCacheDir is also used by the watcher, so cache writes can never become
// build input events when a custom directory or HUAN_HOME lives inside a site.
func commandCacheDir(cmd *cobra.Command) string {
	dir, _ := cmd.Flags().GetString("cacheDir")
	if dir == "" {
		home := plugin.HuanHome()
		if home == "" {
			return ""
		}
		dir = filepath.Join(home, "cache")
	}
	dir = filepath.Join(dir, "markdown")
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}
