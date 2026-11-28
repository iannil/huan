package main

// build_verify.go: `build --verify`. After a successful build (image step
// and snapshot finish included) it runs a clean full build of the same site,
// with the same flags, registry and theme manager but no snapshot session,
// into a temporary directory and compares the two trees with
// snapshot.CompareTrees. Any difference fails the command, so the output is
// only reported OK when it equals what a clean full build produces.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/spf13/cobra"
)

// verifyListLimit is the most paths printed per section of a failed verify.
const verifyListLimit = 50

// errVerifyDiffers marks a verify that found differences, as opposed to one
// that could not run.
var errVerifyDiffers = errors.New("verify: incremental output differs from a clean full build")

// verifyRequest is a parsed --verify; presenceOnly holds the
// --known-instability paths, checked for existence only.
type verifyRequest struct {
	presenceOnly map[string]bool
}

func addBuildVerifyFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("verify", false, "after building, compare the output with a clean full build in a temporary directory")
	cmd.Flags().StringArray("known-instability", nil, "JSON file whose baseline_unstable paths are checked for presence only (requires --verify; repeatable)")
}

// parseVerifyRequest returns nil when --verify is not set. It loads and
// validates every --known-instability file, so a bad file fails the command
// before anything is built.
func parseVerifyRequest(cmd *cobra.Command) (*verifyRequest, error) {
	verify, _ := cmd.Flags().GetBool("verify")
	files, _ := cmd.Flags().GetStringArray("known-instability")
	if !verify {
		if len(files) > 0 {
			return nil, errors.New("--known-instability requires --verify")
		}
		return nil, nil
	}
	presenceOnly, err := loadKnownInstability(files)
	if err != nil {
		return nil, err
	}
	return &verifyRequest{presenceOnly: presenceOnly}, nil
}

// loadKnownInstability reads exact relative output paths from the
// baseline_unstable array of each file, accepting exactly what
// scripts/bench-build.py's load_known_instability accepts: the array is read
// from the file's "build" object when present, else from the top level, and
// every entry must be an exact path, never a glob.
func loadKnownInstability(files []string) (map[string]bool, error) {
	known := map[string]bool{}
	for _, file := range files {
		entries, err := readBaselineUnstable(file)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			rel, ok := entry.(string)
			if !ok || !exactOutputPath(rel) {
				return nil, fmt.Errorf("known instability %s: invalid exact output path %#v", file, entry)
			}
			known[rel] = true
		}
	}
	return known, nil
}

// readBaselineUnstable returns the raw baseline_unstable array of one file.
func readBaselineUnstable(file string) ([]any, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("known instability: %w", err)
	}
	var artifact any
	if err := json.Unmarshal(data, &artifact); err != nil {
		return nil, fmt.Errorf("known instability %s: %w", file, err)
	}
	report, ok := artifact.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("known instability %s: expected a JSON object", file)
	}
	if inner, present := report["build"]; present {
		if report, ok = inner.(map[string]any); !ok {
			return nil, fmt.Errorf("known instability %s: expected \"build\" to be an object", file)
		}
	}
	entries, ok := report["baseline_unstable"].([]any)
	if !ok {
		return nil, fmt.Errorf("known instability %s: expected baseline_unstable array", file)
	}
	return entries, nil
}

// exactOutputPath reports whether rel is a non-empty, relative,
// slash-separated path in clean form with no ".." element and no glob or
// backslash character.
func exactOutputPath(rel string) bool {
	if rel == "" || strings.ContainsAny(rel, `*?[]\`) {
		return false
	}
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return false
		}
	}
	return path.Clean(rel) == rel
}

// runBuildVerify compares the normal build's output with a clean full build
// of env. The clean build has no snapshot session, no markdown cache and no
// timings, and its log and summary output are discarded.
func runBuildVerify(cmd *cobra.Command, env *siteBuildEnv, req *verifyRequest) error {
	return verifyAgainstFull(env.outputDir, cleanBuildFunc(env), req.presenceOnly, verifySnapshotDir(cmd, env), cmd.OutOrStdout())
}

// verifySnapshotDir is the snapshot dir of env's normal build, or "" when the
// build ran with --noCache or --noSnapshot.
func verifySnapshotDir(cmd *cobra.Command, env *siteBuildEnv) string {
	if snapshotFlagsDisable(cmd) {
		return ""
	}
	return snapshot.Dir(absOrClean(env.sourceDir), absOrClean(env.outputDir))
}

// cleanBuildFunc returns the runFull of verifyAgainstFull for env: a full
// build into dir, image pipeline included.
func cleanBuildFunc(env *siteBuildEnv) func(dir string) error {
	return func(dir string) error {
		return runSiteBuild(env, siteBuildRun{
			outputDir: dir,
			logf:      func(string, ...any) {},
			summary:   io.Discard,
		})
	}
}

// verifyAgainstFull runs runFull into a new temporary directory, compares
// publishDir with it and reports the result to out. The temporary directory
// is removed on every path. A difference is an error; it also invalidates
// the snapshot in snapshotDir, if one exists there, since that snapshot
// vouches for the output that just failed.
func verifyAgainstFull(publishDir string, runFull func(dir string) error, presenceOnly map[string]bool, snapshotDir string, out io.Writer) error {
	tmp, err := os.MkdirTemp("", "huan-verify-*")
	if err != nil {
		return fmt.Errorf("verify: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := runFull(tmp); err != nil {
		return fmt.Errorf("verify: clean full build: %w", err)
	}
	diff, err := snapshot.CompareTrees(publishDir, tmp, presenceOnly)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	err = reportVerify(out, diff)
	if errors.Is(err, errVerifyDiffers) {
		invalidateVerifiedSnapshot(snapshotDir, out)
	}
	return err
}

// invalidateVerifiedSnapshot writes the in-progress marker into snapshotDir
// when a snapshot directory exists there, so the next build is full.
func invalidateVerifiedSnapshot(snapshotDir string, out io.Writer) {
	if snapshotDir == "" {
		return
	}
	if info, err := os.Stat(snapshotDir); err != nil || !info.IsDir() {
		return
	}
	if err := snapshot.MarkInProgress(snapshotDir); err != nil {
		fmt.Fprintf(out, "  the build snapshot could not be invalidated: %v; run the next build with --full\n", err)
		return
	}
	fmt.Fprintln(out, "  the build snapshot was invalidated; the next build will be full")
}

// reportVerify prints the verify result and returns an error when the trees
// differ.
func reportVerify(out io.Writer, diff snapshot.TreeDiff) error {
	if diff.Empty() {
		fmt.Fprintf(out, "Verify: OK (%d files, %d exempt)\n", diff.Compared+len(diff.Exempt), len(diff.Exempt))
		for _, rel := range diff.Exempt {
			fmt.Fprintf(out, "  exempt: %s\n", rel)
		}
		return nil
	}
	fmt.Fprintln(out, "Verify: FAILED")
	printVerifySection(out, "only in output", diff.OnlyInA)
	printVerifySection(out, "only in clean build", diff.OnlyInB)
	printVerifySection(out, "different", diff.Different)
	total := len(diff.OnlyInA) + len(diff.OnlyInB) + len(diff.Different)
	return fmt.Errorf("%w (%d paths)", errVerifyDiffers, total)
}

// printVerifySection prints one line per path, at most verifyListLimit.
func printVerifySection(out io.Writer, label string, paths []string) {
	for i, rel := range paths {
		if i == verifyListLimit {
			fmt.Fprintf(out, "  ... and %d more\n", len(paths)-i)
			return
		}
		fmt.Fprintf(out, "  %s: %s\n", label, rel)
	}
}
