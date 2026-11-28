package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/spf13/cobra"
)

var sourceDir string

var rootCmd = &cobra.Command{
	Use:   "huan",
	Short: "A static site generator",
	Long:  "huan is a static site generator written in Go for file-based content publishing.",
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&sourceDir, "source", "s", ".", "source directory containing huan.yaml and content/")
}

// newBuildCmd returns the `build` command with all of its flags.
func newBuildCmd() *cobra.Command {
	buildCmd := &cobra.Command{
		Use:   "build",
		Short: "Build the site",
		RunE:  runBuild,
	}
	addBuildCacheFlags(buildCmd)
	addBuildVerifyFlags(buildCmd)
	buildCmd.Flags().BoolP("buildDrafts", "D", false, "include draft content")
	buildCmd.Flags().BoolP("buildFuture", "F", false, "include content with publishDate in the future")
	buildCmd.Flags().BoolP("buildExpired", "E", false, "include expired content")
	buildCmd.Flags().StringP("destination", "d", "", "filesystem path to write files to (overrides publishDir)")
	buildCmd.Flags().StringP("baseURL", "b", "", "hostname to the root (overrides baseURL)")
	buildCmd.Flags().Bool("timings", false, "report build stage durations")
	buildCmd.Flags().Bool("minify", false, "minify output (overrides config)")
	buildCmd.Flags().String("plugins", "", "path to plugins directory (overrides sourceDir/plugins/)")
	return buildCmd
}

func main() {
	buildCmd := newBuildCmd()

	// serveCmd is the deprecated alias for devCmd.
	// Kept for backward compatibility; removed in the next major version.
	serveCmd := &cobra.Command{
		Use:        "serve",
		Short:      "DEPRECATED: use 'huan dev' instead",
		Hidden:     true,
		Deprecated: "use 'huan dev' instead",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDev(cmd, args)
		},
	}

	serveCmd.Flags().AddFlagSet(devCmd.Flags())

	rootCmd.AddCommand(buildCmd, serveCmd, newDeployCmd(), newPluginCmd(), newReleaseCmd(), newVersionCmd(), newEnvCmd(), newConfigCmd(), newListCmd(), newNewCmd(), newSyncCmd(), newTocCmd(), newExportCmd(), newThemeCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func runBuild(cmd *cobra.Command, args []string) (buildErr error) {
	stopProfile := startCPUProfile()
	defer stopProfile()
	// Build is a short-lived batch process: a higher GC target trades peak
	// memory (~600MB -> ~900MB on a 2.7k-page bilingual site) for roughly
	// 10% less wall time, measured by alternating GOGC=100/200/400 runs.
	// An explicit GOGC from the environment always wins.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(200)
	}
	timings := commandTimings(cmd)
	start := time.Now()
	defer func() { reportTimings(cmd, timings, "build total", start, buildErr) }()
	// --known-instability files are validated before anything is built.
	verify, err := parseVerifyRequest(cmd)
	if err != nil {
		return err
	}
	env, err := prepareSiteBuild(cmd, timings, sourceDir)
	if err != nil {
		return err
	}
	if err := runPrimaryBuild(cmd, timings, env); err != nil {
		return err
	}
	if verify == nil {
		return nil
	}
	// The snapshot session is finished and the markdown cache closed by now.
	return timings.Measure("cli", "verify", func() error { return runBuildVerify(cmd, env, verify) })
}

// siteBuildEnv is what every build of one `build` run shares: the loaded
// config, the parsed flags, the plugin registry and the theme manager. The
// normal build and the --verify clean build both run from it.
type siteBuildEnv struct {
	cfg               *config.Config
	sourceDir         string
	outputDir         string // publish dir of the normal build
	includeDrafts     bool
	includeFuture     bool
	includeExpired    bool
	baseURLOverride   string
	minifyOverride    *bool
	pluginsDir        string // --plugins value; "" means <source>/plugins
	reg               *plugin.Registry
	themeMgr          *theme.Manager
	parallelLanguages bool
}

// siteBuildRun is what differs between the normal build and the --verify
// clean build.
type siteBuildRun struct {
	outputDir     string
	timings       *build.Timings
	markdownCache *build.MarkdownCache
	logf          func(format string, args ...any)
	summary       io.Writer // receives the multi-language summary line
	session       *snapshot.Session
}

// prepareSiteBuild loads the config of source, reads the build flags and
// prepares the plugin registry and the theme manager.
func prepareSiteBuild(cmd *cobra.Command, timings *build.Timings, source string) (*siteBuildEnv, error) {
	var cfg *config.Config
	err := timings.Measure("cli", "config preparation", func() error {
		var err error
		cfg, err = config.Load(source)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	env := &siteBuildEnv{cfg: cfg, sourceDir: source}
	env.outputDir = filepath.Join(source, cfg.PublishDir)
	if dest, _ := cmd.Flags().GetString("destination"); dest != "" {
		env.outputDir = dest
	}

	env.includeDrafts, _ = cmd.Flags().GetBool("buildDrafts")
	env.includeFuture, _ = cmd.Flags().GetBool("buildFuture")
	env.includeExpired, _ = cmd.Flags().GetBool("buildExpired")

	if cmd.Flags().Changed("minify") {
		m, _ := cmd.Flags().GetBool("minify")
		env.minifyOverride = &m
	}

	if bu, _ := cmd.Flags().GetString("baseURL"); bu != "" {
		env.baseURLOverride = bu
	}

	// Create plugin registry and theme manager
	env.pluginsDir, _ = cmd.Flags().GetString("plugins")
	_ = timings.Measure("cli", "registry + theme preparation", func() error {
		env.reg, _ = newPluginRegistry(cfg, source, env.pluginsDir)
		env.themeMgr = theme.NewManager(env.reg)
		if cfg.Theme != "" {
			if err := env.themeMgr.Activate(cfg.Theme); err != nil {
				fmt.Fprintf(os.Stderr, "huan: theme activate %q: %v\n", cfg.Theme, err)
			}
		}

		return nil
	})

	env.parallelLanguages = os.Getenv("HUAN_PARALLEL_LANGS") == "1"
	return env, nil
}

// runPrimaryBuild is the normal build into env.outputDir, with the snapshot
// session and the markdown cache. Both are finished by its deferred calls,
// so they are done when it returns.
func runPrimaryBuild(cmd *cobra.Command, timings *build.Timings, env *siteBuildEnv) (buildErr error) {
	var snap *buildSnapshot
	if env.reg != nil {
		snap = startBuildSnapshot(cmd, timings, buildSnapshotInput{
			cfg:        env.cfg,
			reg:        env.reg,
			themeMgr:   env.themeMgr,
			pluginsDir: env.pluginsDir,
			sourceDir:  env.sourceDir,
			outputDir:  env.outputDir,
			params:     buildSnapshotParams(env.includeDrafts, env.includeFuture, env.includeExpired, env.baseURLOverride, env.minifyOverride),
			parallel:   env.cfg.IsMultiLanguage() && env.parallelLanguages,
		})
	}
	// Runs after the image pipeline on every return path, with its result,
	// and on a panic.
	defer finishSnapshot(snap, &buildErr)

	markdownCache := commandMarkdownCache(cmd, timings)
	defer func() { pruneCommandCache(cmd, markdownCache, timings); markdownCache.Close() }()

	return runSiteBuild(env, siteBuildRun{
		outputDir:     env.outputDir,
		timings:       timings,
		markdownCache: markdownCache,
		logf:          func(format string, args ...any) { fmt.Fprintf(cmd.OutOrStdout(), format, args...) },
		summary:       os.Stdout,
		session:       snap.Session(),
	})
}

// buildOptions is the build.Options of one build of env.
func (env *siteBuildEnv) buildOptions(run siteBuildRun) build.Options {
	opts := build.Options{
		Timings:         run.timings,
		MarkdownCache:   run.markdownCache,
		Logf:            run.logf,
		SourceDir:       env.sourceDir,
		OutputDir:       run.outputDir,
		IncludeDrafts:   env.includeDrafts,
		IncludeFuture:   env.includeFuture,
		IncludeExpired:  env.includeExpired,
		BaseURLOverride: env.baseURLOverride,
		MinifyOverride:  env.minifyOverride,
		PluginRegistry:  env.reg,
		ThemeManager:    env.themeMgr,
		Snapshot:        run.session,
	}
	if env.cfg.IsMultiLanguage() {
		opts.ParallelLanguages = env.parallelLanguages
	}
	return opts
}

// runSiteBuild builds env into run.outputDir and then runs the image
// pipeline on it.
func runSiteBuild(env *siteBuildEnv, run siteBuildRun) error {
	imagePipeline := func() error { return runImagePipeline(env.sourceDir, run.outputDir, env.reg) }
	opts := env.buildOptions(run)

	// Multi-language dispatch: when huan.yaml declares a languages: block,
	// route through BuildMultiSite which renders each language under its
	// baseURL prefix. Single-language configs use the existing BuildSite path.
	if env.cfg.IsMultiLanguage() {
		multiResult, err := build.BuildMultiSite(opts)
		if err != nil {
			return err
		}
		fmt.Fprintln(run.summary, build.SummarizeMultiSite(multiResult))

		// Run image pipeline after build if configured
		if err := run.timings.Measure("cli", "image processing", imagePipeline); err != nil {
			return fmt.Errorf("after build: %w", err)
		}
		return nil
	}

	if _, err := build.BuildSite(opts); err != nil {
		return err
	}

	// Run image pipeline after build if configured
	return run.timings.Measure("cli", "image processing", imagePipeline)
}
