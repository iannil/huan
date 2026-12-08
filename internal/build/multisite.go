package build

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
)

// MultiSiteResult aggregates per-language build results.
type MultiSiteResult struct {
	PerLanguage   []LanguageBuildResult
	TotalDuration time.Duration
}

// LanguageBuildResult pairs a language code with its build Result.
type LanguageBuildResult struct {
	Code   string
	Result *Result
}

// BuildMultiSite renders the site once per configured language under each language's baseURL prefix.
func BuildMultiSite(opts Options) (*MultiSiteResult, error) {
	result, masterCfg, subs, avail, err := buildMultiSite(opts, opts.Engine != nil)
	if err != nil {
		return result, err
	}
	if opts.Engine != nil {
		opts.Engine.captureMultiLang(masterCfg, opts, subs, avail)
	}
	return result, nil
}

func buildMultiSite(opts Options, captureEngines bool) (*MultiSiteResult, *config.Config, []*langSubEngine, map[string]map[string]bool, error) {
	multiStart := time.Now()
	var masterCfg *config.Config
	if err := opts.Timings.Measure("multi", "load config", func() error {
		var err error
		masterCfg, err = config.Load(opts.SourceDir)
		return err
	}); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("load config: %w", err)
	}
	if !masterCfg.IsMultiLanguage() {
		return nil, nil, nil, nil, fmt.Errorf("BuildMultiSite: cfg has no languages: block; use BuildSite for single-language builds")
	}
	if opts.BaseURLOverride != "" {
		masterCfg.BaseURL = opts.BaseURLOverride
	}

	var inputs *buildInputs
	if err := opts.Timings.Measure("multi", "shared input preparation", func() error {
		var err error
		inputs, err = loadBuildInputsWithCache(opts.SourceDir, masterCfg, opts.Timings, opts.ParseCache)
		return err
	}); err != nil {
		return nil, nil, nil, nil, err
	}

	defaultCode := masterCfg.DefaultLanguageCode()
	result := &MultiSiteResult{}
	langs := masterCfg.SortedLanguages()
	// Default language builds into publishDir root and cleans it, so hoist it first.
	for i, entry := range langs {
		if entry.Code == defaultCode {
			langs = slices.Insert(slices.Delete(langs, i, i+1), 0, entry)
			break
		}
	}

	specs := make([]languageSpec, 0, len(langs))
	var subs []*langSubEngine
	if captureEngines {
		subs = make([]*langSubEngine, 0, len(langs))
	}
	for _, entry := range langs {
		spec := makeLanguageSpec(opts, masterCfg, entry, defaultCode, inputs.available)
		if captureEngines {
			sub := NewIncrementalEngine(spec.opts)
			spec.opts.Engine = sub
			subs = append(subs, &langSubEngine{
				code: spec.code, isDefault: spec.isDefault, urlPrefix: spec.urlPrefix,
				staticRoot: spec.opts.StaticRoot, engine: sub,
			})
		}
		specs = append(specs, spec)
	}

	if opts.ParallelLanguages && len(specs) > 1 {
		detachSnapshot(opts.Snapshot, specs)
		if err := opts.Timings.Measure("multi", "parallel language builds", func() error {
			return buildLanguagesParallel(opts, specs, inputs)
		}); err != nil {
			return result, nil, nil, nil, err
		}
	} else {
		registerSnapshotLanguages(opts.Snapshot, specs)
		for i := range specs {
			built, err := buildSiteWithInputs(specs[i].opts, inputs)
			if err != nil {
				return result, nil, nil, nil, fmt.Errorf("build language %s: %w", specs[i].code, err)
			}
			specs[i].result = built
		}
	}

	if captureEngines {
		for _, ls := range subs {
			finalDir := opts.OutputDir
			if !ls.isDefault {
				finalDir = filepath.Join(opts.OutputDir, filepath.FromSlash(ls.urlPrefix))
			}
			ls.engine.RebindOutputDir(finalDir)
		}
	}

	for _, s := range specs {
		result.PerLanguage = append(result.PerLanguage, LanguageBuildResult{Code: s.code, Result: s.result})
	}
	result.TotalDuration = time.Since(multiStart)
	return result, masterCfg, subs, inputs.available, nil
}

type languageSpec struct {
	code       string
	isDefault  bool
	urlPrefix  string
	stagingDir string
	opts       Options
	result     *Result
}

func makeLanguageSpec(opts Options, masterCfg *config.Config, entry config.LanguageEntry, defaultCode string, available map[string]map[string]bool) languageSpec {
	code, lang := entry.Code, entry.Lang
	isDefault := code == defaultCode
	urlPrefix := strings.Trim(lang.BaseURL, "/")

	langCfg := *masterCfg
	if lang.Title != "" {
		langCfg.Title = lang.Title
	}
	applyLanguageParams(&langCfg.Params, lang.Params)
	langCfg.LanguageCode = code
	if lang.LanguageCode != "" {
		langCfg.LanguageCode = lang.LanguageCode
	}
	if lang.BaseURL != "" {
		langCfg.BaseURL = strings.TrimRight(masterCfg.BaseURL, "/") + "/" + urlPrefix + "/"
	}

	langOpts := opts
	langOpts.Engine = nil
	langOpts.BaseURLOverride = ""
	if !isDefault {
		langOpts.OutputDir = filepath.Join(opts.OutputDir, filepath.FromSlash(urlPrefix))
	}
	langOpts.CfgOverride = &langCfg
	langOpts.AvailableTranslations = available
	langOpts.StaticExclude = lang.StaticExclude
	langOpts.StaticRoot = lang.StaticRoot
	langOpts.CheckStaticParity = true
	langOpts.PageFilter = makeLanguagePageFilter(code, defaultCode, isDefault, lang)
	langOpts.snapshotLang = code
	return languageSpec{code: code, isDefault: isDefault, urlPrefix: urlPrefix, opts: langOpts}
}

func buildLanguagesParallel(opts Options, specs []languageSpec, inputs *buildInputs) error {
	stagingRoot, err := os.MkdirTemp(filepath.Dir(opts.OutputDir), ".huan-multi-*")
	if err != nil {
		return fmt.Errorf("create multi-language staging: %w", err)
	}
	defer os.RemoveAll(stagingRoot)

	perLangWorkers := parallelLanguageWorkers(len(specs), opts.MaxWorkers)
	var wg sync.WaitGroup
	errs := make([]error, len(specs))
	for i := range specs {
		name := strings.NewReplacer("/", "_", "\\", "_").Replace(specs[i].code)
		if name == "" {
			name = "default"
		}
		stageDir := filepath.Join(stagingRoot, name)
		specs[i].opts.OutputDir, specs[i].opts.MaxWorkers, specs[i].stagingDir = stageDir, perLangWorkers, stageDir
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			specs[i].result, errs[i] = buildSiteWithInputs(specs[i].opts, inputs)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("build language %s: %w", specs[i].code, err)
		}
	}
	return mergeStagedLanguageOutputs(opts.OutputDir, specs)
}

func parallelLanguageWorkers(langCount, requested int) int {
	total := requested
	if total <= 0 {
		total = runtime.GOMAXPROCS(0)
	}
	return max(max(total, 1)/max(langCount, 1), 1)
}

func makeLanguagePageFilter(code, defaultCode string, isDefault bool, lang config.LanguageConfig) func(*content.Page) bool {
	return func(p *content.Page) bool {
		if isDefault {
			return p.Language == "" || p.Language == code
		}
		top := config.TopSection(p.RelPath)
		isIndex := strings.HasPrefix(filepath.Base(p.RelPath), "_index.")
		switch {
		case slices.Contains(lang.ExcludeSections, top):
			return false
		case slices.Contains(lang.CatalogSections, top):
			return isIndex && p.Language == code
		case slices.Contains(lang.NeutralSections, top):
			if isIndex {
				return p.Language == code
			}
			return p.Language == "" || p.Language == defaultCode
		default:
			return p.Language == code
		}
	}
}

func mergeStagedLanguageOutputs(finalDir string, staged []languageSpec) error {
	if err := os.RemoveAll(finalDir); err != nil {
		return fmt.Errorf("remove previous publish dir: %w", err)
	}
	var defaultLang *languageSpec
	var others []languageSpec
	for i := range staged {
		if staged[i].isDefault {
			defaultLang = &staged[i]
		} else {
			others = append(others, staged[i])
		}
	}
	if defaultLang == nil {
		return fmt.Errorf("merge staged outputs: missing default language")
	}
	if err := promoteStagedDir(defaultLang.stagingDir, finalDir); err != nil {
		return fmt.Errorf("merge language %s: %w", defaultLang.code, err)
	}
	for _, s := range others {
		if s.urlPrefix == "" {
			return fmt.Errorf("language %s: non-default language needs baseURL prefix for parallel merge", s.code)
		}
		if err := promoteStagedDir(s.stagingDir, filepath.Join(finalDir, filepath.FromSlash(s.urlPrefix))); err != nil {
			return fmt.Errorf("merge language %s: %w", s.code, err)
		}
	}
	return nil
}

func promoteStagedDir(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(dest); err == nil {
		return copyDirMerge(src, dest)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(src, dest); err == nil {
		return nil
	}
	return copyDirMerge(src, dest)
}

func copyDirMerge(src, dest string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func applyLanguageParams(dst *config.ParamsConfig, lang config.LanguageParamsConfig) {
	if lang.SubTitle != "" {
		dst.SubTitle = lang.SubTitle
	}
	if lang.FooterSlogan != "" {
		dst.FooterSlogan = lang.FooterSlogan
	}
	if lang.Description != "" {
		dst.Description = lang.Description
	}
	if len(lang.Keywords) > 0 {
		dst.Keywords = lang.Keywords
	}
}

// SummarizeMultiSite formats a one-line CLI summary for a MultiSiteResult.
func SummarizeMultiSite(r *MultiSiteResult) string {
	if r == nil || len(r.PerLanguage) == 0 {
		return "no languages built"
	}
	parts := make([]string, 0, len(r.PerLanguage))
	for _, lb := range r.PerLanguage {
		if lb.Result == nil {
			parts = append(parts, lb.Code+"=?")
		} else {
			parts = append(parts, fmt.Sprintf("%s=%d pages", lb.Code, lb.Result.PagesRendered))
		}
	}
	return fmt.Sprintf("built %d languages: %s (%s)", len(r.PerLanguage), strings.Join(parts, " "), r.TotalDuration.Round(time.Millisecond))
}
